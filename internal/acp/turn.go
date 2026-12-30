package acp

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"
)

var (
	ErrImages       = errors.New("Kiro did not advertise image prompts")
	ErrTools        = errors.New("Kiro did not advertise HTTP MCP servers")
	ErrEffort       = errors.New("reasoning_effort not available for this model")
	ErrToolRequired = errors.New("Kiro did not request the required function")
)

// Block is an ACP content block. Image data is standard Base64, not a data URL.
type Block struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}

func Text(s string) Block { return Block{Type: "text", Text: s} }

type Function struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"inputSchema"`
}

// Session is an internal continuation handle, never a client routing hint.
// Only the MCP name survives a reload; each fresh CLI gets a new listener and secret.
type Session struct {
	ID         string    `json:"id"`
	BridgeName string    `json:"bridgeName,omitempty"`
	Turn       int       `json:"turn"`
	LastUsed   time.Time `json:"lastUsed"`
	live       *lease    // process-local, single use; never serialized
}

type Request struct {
	Model  string
	Prompt []Block
	// Send Delta instead of Prompt only after a successful load.
	Resume      Session
	ResumeAge   time.Duration
	KeepAlive   bool
	Delta       []Block
	OnSession   func(reused bool)
	Effort      string
	Sampling    map[string]float64
	OnIgnored   func([]string)
	Functions   []Function
	RequireTool bool
}

type Call struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type Result struct {
	Session    Session       `json:"-"` // only when the CLI supports session/load
	Reused     bool          `json:"-"`
	Warm       bool          `json:"-"` // same CLI process, not necessarily a cache hit
	ReuseAge   time.Duration `json:"-"`
	Model      string        `json:"-"` // selected model for billing the kiro-default alias
	StopReason string        `json:"stopReason"`
	Call       *Call         `json:"-"`
	Credits    *float64      `json:"-"`
	Tokens     *Tokens       `json:"-"`
	Ignored    []string      `json:"-"`
}

type Tokens struct {
	Prompt     int64          `json:"prompt_tokens"`
	Completion int64          `json:"completion_tokens"`
	Total      int64          `json:"total_tokens"`
	Details    *PromptDetails `json:"prompt_tokens_details,omitempty"`
}

type PromptDetails struct {
	Cached int64 `json:"cached_tokens"`
}

// ACP and OpenAI count cache reads within total input. A reported zero is
// meaningful; missing, malformed or impossible counts are not cache misses.
func promptDetails(fields map[string]json.RawMessage, input int64) *PromptDetails {
	var info struct {
		Cached json.RawMessage `json:"cached_tokens"`
	}
	_ = json.Unmarshal(fields["prompt_tokens_details"], &info)
	if len(info.Cached) == 0 {
		_ = json.Unmarshal(fields["input_tokens_details"], &info)
	}
	for _, raw := range []json.RawMessage{fields["cachedReadTokens"], fields["cacheReadInputTokens"], info.Cached} {
		if n, err := strconv.ParseInt(string(raw), 10, 64); err == nil && n >= 0 && n <= input {
			return &PromptDetails{Cached: n}
		}
	}
	return nil
}

// Credits and context occupancy are not token counts. Only translate an explicit
// per-turn input/output pair if a provider actually includes one.
func (result *Result) readTokens(data json.RawMessage) {
	var fields map[string]json.RawMessage
	if len(data) == 0 || json.Unmarshal(data, &fields) != nil {
		return
	}
	for _, names := range [][2]string{{"inputTokens", "outputTokens"}, {"input_tokens", "output_tokens"}, {"prompt_tokens", "completion_tokens"}} {
		in, errIn := strconv.ParseInt(string(fields[names[0]]), 10, 64)
		out, errOut := strconv.ParseInt(string(fields[names[1]]), 10, 64)
		if errIn == nil && errOut == nil && in >= 0 && out >= 0 && in <= math.MaxInt64-out {
			details := promptDetails(fields, in)
			if details == nil && result.Tokens != nil && result.Tokens.Prompt == in && result.Tokens.Completion == out {
				// A final usage snapshot may omit the earlier breakdown.
				details = result.Tokens.Details
			}
			result.Tokens = &Tokens{Prompt: in, Completion: out, Total: in + out, Details: details}
			return
		}
	}
}

func (result *Result) metering(meta json.RawMessage) {
	var turn struct {
		Kind      string `json:"kind"`
		Summaries []struct {
			Unit  string   `json:"unit"`
			Usage *float64 `json:"usage"`
		} `json:"promptTurnSummaries"`
		TokenUsage json.RawMessage `json:"tokenUsage"`
	}
	if json.Unmarshal(meta, &turn) != nil || turn.Kind != "turn_completion" {
		return
	}
	// A turn_completion is a snapshot for this prompt, not a delta. Sum its
	// credit entries once even if the CLI repeats or revises the snapshot.
	var total float64
	for _, s := range turn.Summaries {
		if s.Unit == "credit" && s.Usage != nil && *s.Usage >= 0 {
			total += *s.Usage
			result.Credits = &total
		}
	}
	result.readTokens(turn.TokenUsage)
}

type option struct {
	Value   string   `json:"value"`
	Options []option `json:"options"`
}

type sessionConfig struct {
	SessionID     string `json:"sessionId"`
	ConfigOptions []struct {
		ID      string   `json:"id"`
		Current any      `json:"currentValue"`
		Options []option `json:"options"`
	} `json:"configOptions"`
}

func (cfg sessionConfig) values(id string) (string, []string) {
	var values []string
	add := func(value string) {
		if value != "" && !slices.Contains(values, value) {
			values = append(values, value)
		}
	}
	for _, opt := range cfg.ConfigOptions {
		if opt.ID != id {
			continue
		}
		current, _ := opt.Current.(string)
		add(current)
		for _, item := range opt.Options {
			add(item.Value)
			for _, child := range item.Options {
				add(child.Value)
			}
		}
		return current, values
	}
	return "", nil
}

// Option lists can change after selecting a model. Use each new response as the
// source of truth; never inject unadvertised fields into session/prompt.
func (r *rpc) configure(cfg sessionConfig, req Request) error {
	set := func(id, value string, unavailable error) error {
		current, values := cfg.values(id)
		if !slices.Contains(values, value) {
			return unavailable
		}
		if current == value {
			return nil
		}
		var updated sessionConfig
		err := r.call("session/set_config_option", object{"sessionId": r.sessionID, "configId": id, "value": value}, &updated, nil)
		if errors.Is(err, errInvalidOption) {
			return unavailable
		}
		if err != nil {
			return err
		}
		if chosen, _ := updated.values(id); chosen != value {
			return fmt.Errorf("Kiro did not confirm %s", id)
		}
		cfg = updated
		return nil
	}
	if req.Model != DefaultModel {
		if err := set("model", req.Model, ErrModel); err != nil {
			return err
		}
	}
	if req.Effort != "" {
		if err := set("effortLevel", req.Effort, ErrEffort); err != nil {
			return err
		}
	}
	// Stock V3 currently exposes none of these. An ACP select is usable only
	// when its ID and an exact numeric choice are both present.
	for _, p := range []struct {
		name string
		ids  []string
	}{
		{"temperature", []string{"temperature"}}, {"top_p", []string{"topP", "top_p"}},
		{"max_tokens", []string{"maxTokens", "max_tokens", "maxOutputTokens"}},
		{"max_completion_tokens", []string{"maxCompletionTokens", "max_completion_tokens", "maxOutputTokens"}},
	} {
		n, ok := req.Sampling[p.name]
		if !ok {
			continue
		}
		applied := false
		for _, id := range p.ids {
			_, values := cfg.values(id)
			for _, value := range values {
				if v, err := strconv.ParseFloat(value, 64); err == nil && v == n {
					if err := set(id, value, errInvalidOption); err != nil {
						return err
					}
					applied = true
					break
				}
			}
			if applied {
				break
			}
		}
		if !applied {
			r.turn.Ignored = append(r.turn.Ignored, p.name)
		}
	}
	return nil
}
