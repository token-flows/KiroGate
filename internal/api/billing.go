package api

import (
	"encoding/json"
	"math"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/tiktoken-go/tokenizer/codec"

	"kiroacp/internal/acp"
)

// Integer billionths keep accumulated usage and quota comparisons stable
// across repeated requests, including after a JSON round trip.
const scale = 1_000_000_000

func nanos(value float64) int64 {
	if value >= float64(math.MaxInt64)/scale {
		return math.MaxInt64
	}
	return max(0, int64(math.Round(value*scale)))
}

func addCount(a, b int64) int64 { return a + min(math.MaxInt64-a, b) }

type usage struct {
	cacheMethod      string // per-turn provenance; persisted on charge only
	Requests         int64  `json:"requests"`
	InputTokens      int64  `json:"inputTokens"`
	DeltaInputTokens int64  `json:"deltaInputTokens"` // text sent this turn, not the uncached input
	OutputTokens     int64  `json:"outputTokens"`
	ReusedSessions   int64  `json:"reusedSessions"` // successful ACP continuations, not prompt cache hits
	WarmSessions     int64  `json:"warmSessions"`   // reused CLI processes
	CachedTokens     int64  `json:"cachedTokens"`
	CacheInputTokens int64  `json:"cacheInputTokens"` // only inputs with reported or estimated cache reads
	EstimatedCache   int64  `json:"estimatedCache"`   // turns with estimated cache reads, including zero
	CostNanos        int64  `json:"costNanos"`
	CreditsNanos     int64  `json:"creditsNanos"`
	EstimatedCredits int64  `json:"estimatedCredits"` // number of turns using fallback credits
	EstimatedTokens  int64  `json:"estimatedTokens"`  // number of turns using local BPE counts
}

func (u *usage) add(delta usage) {
	u.Requests += delta.Requests
	u.InputTokens = addCount(u.InputTokens, delta.InputTokens)
	u.DeltaInputTokens = addCount(u.DeltaInputTokens, delta.DeltaInputTokens)
	u.OutputTokens = addCount(u.OutputTokens, delta.OutputTokens)
	u.ReusedSessions += delta.ReusedSessions
	u.WarmSessions += delta.WarmSessions
	u.CachedTokens = addCount(u.CachedTokens, delta.CachedTokens)
	u.CacheInputTokens = addCount(u.CacheInputTokens, delta.CacheInputTokens)
	u.EstimatedCache += delta.EstimatedCache
	u.CostNanos = addCount(u.CostNanos, delta.CostNanos)
	u.CreditsNanos = addCount(u.CreditsNanos, delta.CreditsNanos)
	u.EstimatedCredits += delta.EstimatedCredits
	u.EstimatedTokens += delta.EstimatedTokens
}

// Kiro baseline from kiro2cc-proxy's model/usage/pricing.rs. This is NOT
// the public model catalog or a charge per request. Price all input at the
// uncached rate; only convert dollars to credits when Kiro omits metering.
func modelRates(model string, input int64) (inUSD, outUSD, creditsPerUSD float64) {
	id := strings.NewReplacer(".", "-", " ", "-").Replace(strings.ToLower(model))
	switch {
	case strings.Contains(id, "opus-4-5"), strings.Contains(id, "opus-4-6"):
		return 5, 25, 1.90
	case strings.Contains(id, "opus"):
		return 5, 25, 2.36
	case strings.Contains(id, "haiku-5-5"):
		if input > 100_000 {
			return 0.5, 2.5, 1.43
		}
		return 0.1, 0.5, 1.43
	case strings.Contains(id, "haiku"):
		return 1, 5, 1.43
	case strings.Contains(id, "fable"):
		return 3, 15, 2.36
	default:
		return 3, 15, 1.43
	}
}

var localCodec = sync.OnceValue(codec.NewCl100kBase)

// Bound both the cost of tokenizing long unbroken strings and the amount of
// streamed output retained. Keep UTF-8 characters intact across block cuts.
type tokenCounter struct {
	pending string
	count   int64
}

func (c *tokenCounter) append(text string) {
	if c.pending != "" {
		text = c.pending + text
	}
	for len(text) > 1024 {
		cut := 1024
		for !utf8.RuneStart(text[cut]) {
			cut--
		}
		c.count += countBlock(text[:cut])
		text = text[cut:]
	}
	c.pending = text
}

func countBlock(text string) int64 {
	if text == "" {
		return 0
	}
	ids, _, err := localCodec().Encode(text)
	if err != nil {
		return int64(utf8.RuneCountInString(text))
	}
	return int64(len(ids))
}

func countText(text string) int64 {
	var c tokenCounter
	c.append(text)
	return c.count + countBlock(c.pending)
}

func inputTokens(req *chatRequest, functions []acp.Function) (total, last int64) {
	var count int64
	for i, m := range req.Messages {
		before := count
		parts, _ := contentParts(m.Content, true) // already validated by prompt
		for _, part := range parts {
			if part.Type == "text" && part.Text != nil {
				count += countText(*part.Text)
			}
		}
		for _, call := range m.ToolCalls {
			count += countText(call.Function.Name) + countText(call.Function.Arguments)
		}
		if i == len(req.Messages)-1 {
			last = count - before
		}
	}
	for _, f := range functions {
		schema, _ := json.Marshal(f.Parameters)
		count += countText(f.Name) + countText(f.Description) + countText(string(schema))
	}
	return max(1, count), last
}

func bill(model string, req *chatRequest, functions []acp.Function, output tokenCounter, result acp.Result) usage {
	u := usage{Requests: 1}
	if result.Reused {
		u.ReusedSessions = 1
	}
	if result.Warm {
		u.WarmSessions = 1
	}
	var localInput, last int64
	if result.Tokens == nil || result.Reused {
		localInput, last = inputTokens(req, functions)
	}
	if result.Tokens != nil {
		u.InputTokens = max(0, result.Tokens.Prompt)
		u.OutputTokens = max(0, result.Tokens.Completion)
		if details := result.Tokens.Details; details != nil {
			u.CachedTokens = details.Cached
			u.CacheInputTokens = u.InputTokens
		}
	} else {
		u.EstimatedTokens = 1
		u.InputTokens = localInput
		u.OutputTokens = output.count + countBlock(output.pending)
		if result.Call != nil {
			u.OutputTokens += countText(result.Call.Name) + countText(result.Call.Arguments)
		}
	}
	u.DeltaInputTokens = u.InputTokens
	if result.Reused {
		u.DeltaInputTokens = last
	}
	if result.Tokens != nil && result.Tokens.Details != nil {
		u.cacheMethod = "upstream"
	} else {
		u.cacheEstimate(model, req, result, localInput, last)
	}
	in, out, conversion := modelRates(model, u.InputTokens)
	cost := (float64(u.InputTokens)*in + float64(u.OutputTokens)*out) / 1_000_000
	u.CostNanos = nanos(cost)
	if result.Credits != nil {
		u.CreditsNanos = nanos(*result.Credits) // includes the upstream model rate, even when zero
	} else {
		u.EstimatedCredits = 1
		u.CreditsNanos = nanos(cost * conversion)
	}
	return u
}
