package api

import (
	"context"
	"encoding/json"
	"math"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kiroacp/internal/acp"
)

func TestEstimatedReadCalibration(t *testing.T) {
	for _, tc := range []struct {
		model                 string
		input, output, prefix int64
		credits               float64
		want                  int64
		source                string
	}{
		{"claude-opus-5.5", 11965, 80, 11800, 0.117080313, 9780, "credits"},
		{"claude-opus-5-5", 11746, 122, 11500, 0.11206889, 10723, "credits"},
		{"claude-opus-5.5", 11965, 80, 100, 0.117080313, 100, "credits"},
		{"claude-opus-5.5", 11965, 80, 11800, 1, 0, "credits"},
		{"claude-opus-5.5", 4095, 0, 4096, 1, 4095, "prefix"},
		{"claude-haiku-5.5", 100001, 1, 99000, (8.757*90001 + 0.885*10000 + 45) / 1e6, 10000, "credits"},
		{"auto", 11965, 80, 11800, 0.117080313, 11800, "prefix"},
		{"claude-opus-5.5", 11965, 80, 11800, math.NaN(), 11800, "prefix"},
	} {
		got, source := estimateRead(tc.model, tc.input, tc.output, tc.prefix, &tc.credits)
		if got != tc.want || source != tc.source {
			t.Errorf("%+v -> %d %s", tc, got, source)
		}
	}
}

func TestCacheEstimateProvenance(t *testing.T) {
	var req chatRequest
	if err := json.Unmarshal([]byte(`{"messages":[`+continuedHistory+`],`+tools+`}`), &req); err != nil {
		t.Fatal(err)
	}
	turn, err := req.prompt(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	credit := 0.125
	base := acp.Result{Reused: true, Warm: true, StopReason: "end_turn", Credits: &credit}
	measure := func(r acp.Result) usage { return bill("auto", &req, turn.Functions, tokenCounter{}, r) }
	u := measure(base)
	if u.CreditsNanos != 125000000 || u.EstimatedCredits != 0 || u.EstimatedCache != 1 || u.cacheMethod != "prefix" || u.WarmSessions != 1 || u.DeltaInputTokens != countText("follow up") || u.CachedTokens != u.InputTokens-u.DeltaInputTokens || u.CachedTokens <= 0 {
		t.Fatalf("unexpected estimates %+v", u)
	}
	for _, r := range []acp.Result{
		{StopReason: "end_turn"},
		{Reused: true, StopReason: "end_turn", ReuseAge: 5 * time.Minute},
		{Reused: true, StopReason: "max_tokens"},
		{Reused: true, StopReason: "interrupted"},
		{Reused: true, StopReason: "tool_calls", Call: &acp.Call{Name: "weather"}},
	} {
		got := measure(r)
		if got.EstimatedCache != 0 || got.CachedTokens != 0 || got.CacheInputTokens != 0 || got.cacheMethod != "" {
			t.Fatal("unsupported estimate", got)
		}
		if !r.Reused && (got.DeltaInputTokens != u.InputTokens || got.CostNanos != u.CostNanos) {
			t.Fatal("estimate changed local cost")
		}
	}
	base.Tokens = &acp.Tokens{Prompt: 10, Completion: 3, Total: 13}
	got := measure(base)
	if got.EstimatedTokens != 0 || got.EstimatedCache != 1 || got.CachedTokens > 10-got.DeltaInputTokens {
		t.Fatal("ignored measured input", got)
	}
	for _, cached := range []int64{0, 6} {
		base.Tokens.Details = &acp.PromptDetails{Cached: cached}
		got := measure(base)
		if got.CachedTokens != cached || got.CacheInputTokens != 10 || got.EstimatedCache != 0 || got.cacheMethod != "upstream" {
			t.Fatal("lost explicit cache value", got)
		}
	}
}

type creditsBackend struct{ chatFunc }

func (creditsBackend) Chat(_ context.Context, turn acp.Request, emit func(string) error) (acp.Result, error) {
	credit := 0.08
	reused := turn.Resume.ID != ""
	turn.OnSession(reused)
	return acp.Result{Session: acp.Session{ID: "hidden-raw-session-id", Turn: turn.Resume.Turn + 1}, StopReason: "end_turn", Reused: reused, Warm: reused, Credits: &credit}, emit("ok!")
}

func TestOpenAIUsageFallback(t *testing.T) {
	for _, tc := range []struct{ enabled, admin, stream, include bool }{
		{}, {stream: true, include: true}, {enabled: true}, {enabled: true, stream: true}, {enabled: true, stream: true, include: true}, {admin: true, stream: true, include: true},
	} {
		s := adminServer(t, creditsBackend{}, 1, filepath.Join(t.TempDir(), "concurrency.json"))
		s.ReportEstimates.Store(tc.enabled)
		path, token := route, "proxy"
		if tc.admin {
			path, token = "/admin/api-keys/primary/chat/completions", "secret"
		}
		ask := func(history string) *httptest.ResponseRecorder {
			body := `{"messages":[` + history + `]`
			if tc.stream {
				body += `,"stream":true`
			}
			if tc.include {
				body += `,"stream_options":{"include_usage":true}`
			}
			return withKey(s, token, "POST", path, body+`}`)
		}
		first := ask(initialHistory)
		if strings.Contains(first.Body.String(), `"cached_tokens"`) {
			t.Fatal("inferred first turn cache")
		}
		w := ask(continuedHistory)
		body := w.Body.String()
		if w.Code != 200 || strings.Contains(body, "hidden-raw-session-id") || strings.Contains(body, "session_ref") != tc.admin {
			t.Fatalf("%+v: leaked/invalid response: %s", tc, body)
		}
		k := s.keys.keys[primaryID]
		if k.Totals.Requests != 2 || k.Totals.CreditsNanos != 160000000 || k.Totals.EstimatedCache != 1 || k.Totals.WarmSessions != 1 || k.Recent[0].SessionRef != k.Recent[1].SessionRef || len(k.Recent[0].SessionRef) != 12 || k.Recent[0].SessionTurn != 2 || k.Recent[0].CacheSource != "prefix" {
			t.Fatal("incorrect ledger", k.Totals)
		}
		if !(tc.enabled || tc.admin) || tc.stream && !tc.include {
			if strings.Contains(body, `"prompt_tokens"`) || strings.Contains(body, `"kiro_usage"`) {
				t.Fatal("estimate not requested", body)
			}
			continue
		}
		if tc.stream {
			if strings.Count(body, `"choices":[]`) != 1 || !strings.HasSuffix(body, "\n\ndata: [DONE]\n\n") {
				t.Fatal(body)
			}
			parts := strings.Split(body, "\n\n")
			body = strings.TrimPrefix(parts[len(parts)-3], "data: ")
		}
		var rsp struct {
			Usage acp.Tokens `json:"usage"`
			Meta  struct {
				Estimated bool   `json:"tokens_estimated"`
				Cache     bool   `json:"cache_estimated"`
				Source    string `json:"cache_source"`
				Mode      string `json:"session_mode"`
				Turn      int    `json:"session_turn"`
			} `json:"kiro_usage"`
		}
		if err := json.Unmarshal([]byte(body), &rsp); err != nil {
			t.Fatal(err)
		}
		u := rsp.Usage
		if !rsp.Meta.Estimated || !rsp.Meta.Cache || rsp.Meta.Source != "prefix" || u.Prompt != k.Recent[0].InputTokens || u.Total != u.Prompt+u.Completion || u.Details == nil || u.Details.Cached <= 0 || u.Details.Cached != k.Recent[0].CachedTokens {
			t.Fatal(body)
		}
		if tc.admin && (rsp.Meta.Mode != "warm" || rsp.Meta.Turn != 2) {
			t.Fatal(body)
		}
	}
}
