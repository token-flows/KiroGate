package api

import (
	"math"
	"strings"
	"time"

	"kiroacp/internal/acp"
)

// Empirical credits per million tokens (kiro2cc-proxy, model/usage/pricing.rs).
// These rates only refine a cache estimate, never the amount of credits charged.
type creditRates struct{ fresh, read, output float64 }

var measuredRates = map[string]creditRates{
	"haiku-4-5":  {1.735, 0.916, 55.6},
	"haiku-5-5":  {1.78, 0.186, 9},
	"sonnet-4-5": {5.684, 3.002, 165.8},
	"sonnet-4-6": {5.613, 2.963, 164.7},
	"sonnet-5":   {6.295, 3.322, 186.1},
	"sonnet-5-5": {12.626, 3.370, 192.4},
	"opus-4-5":   {9.344, 4.932, 278.7},
	"opus-4-6":   {9.558, 5.105, 279.3},
	"opus-4-7":   {11.409, 6.028, 329.1},
	"opus-4-8":   {10.729, 5.661, 326.6},
	"opus-5":     {10.706, 5.649, 315.2},
	"opus-5-5":   {19.286, 5.235, 296.7},
}

func estimateRead(model string, input, output, prefix int64, credits *float64) (int64, string) {
	upper := max(0, min(input, prefix))
	id := strings.TrimPrefix(strings.ReplaceAll(strings.ToLower(model), ".", "-"), "claude-")
	if id == "sonnet-5-6" || id == "opus-5-6" {
		id = strings.TrimSuffix(id, "6") + "5"
	}
	rate, ok := measuredRates[id]
	if !ok || input < 4096 || credits == nil || !(*credits > 0) || math.IsInf(*credits, 0) {
		return upper, "prefix"
	}
	if id == "haiku-5-5" && input > 100_000 {
		rate = creditRates{8.757, 0.885, 45}
	}
	saved := float64(input)*rate.fresh + float64(output)*rate.output - *credits*1e6
	read := math.Round(saved / (rate.fresh - rate.read))
	if read >= float64(upper) {
		return upper, "credits"
	}
	return int64(max(0, read)), "credits"
}

// The last user message was not in the matched transcript. Historical tokens
// are an upper bound, not proof of a cache hit. Avoid inferring across long
// idle periods, interrupted turns, or sessions without an exact continuation.
func (u *usage) cacheEstimate(model string, req *chatRequest, result acp.Result, localInput, last int64) {
	if !result.Reused || result.StopReason != "end_turn" || result.Call != nil || result.ReuseAge < 0 || result.ReuseAge >= 5*time.Minute ||
		len(req.history) < 3 || last <= 0 || localInput <= last || u.InputTokens <= 0 || (result.Tokens != nil && result.Tokens.Details != nil) {
		return
	}
	prefix := localInput - last
	if result.Tokens != nil {
		// Never reinterpret a provider's larger total as additional cached text.
		prefix = min(prefix, max(0, u.InputTokens-last))
	}
	if prefix == 0 {
		return
	}
	u.CachedTokens, u.cacheMethod = estimateRead(model, u.InputTokens, u.OutputTokens, prefix, result.Credits)
	u.CacheInputTokens, u.EstimatedCache = u.InputTokens, 1
}
