package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"kiroacp/internal/acp"
)

type sessionBackend struct {
	chatFunc
	calls []acp.Request
}

func (b *sessionBackend) Chat(_ context.Context, turn acp.Request, emit func(string) error) (acp.Result, error) {
	b.calls = append(b.calls, turn)
	id := turn.Resume.ID
	reused := id != ""
	if !reused {
		id = fmt.Sprintf("private-id-%d", len(b.calls))
	}
	turn.OnSession(reused)
	session := acp.Session{ID: id, Turn: turn.Resume.Turn + 1}
	if len(turn.Functions) > 0 {
		session.BridgeName = "kiroacp-0123456789ab"
	}
	result := acp.Result{Session: session, Reused: reused, ReuseAge: turn.ResumeAge, StopReason: "end_turn"}
	if reused {
		result.Tokens = &acp.Tokens{Prompt: 100, Completion: 5, Total: 105, Details: &acp.PromptDetails{Cached: 80}}
	}
	for _, chunk := range []string{"ok", "!"} {
		if err := emit(chunk); err != nil {
			return result, err
		}
	}
	return result, nil
}

const initialHistory = `{"role":"system","content":"rules"},{"role":"user","content":"question"}`
const continuedHistory = initialHistory + `,{"role":"assistant","content":"ok!"},{"role":"user","content":"follow up"}`

func TestSessionContinuation(t *testing.T) {
	backend := &sessionBackend{}
	s := adminServer(t, backend, 4, filepath.Join(t.TempDir(), "concurrency.json"))
	id, token := createKey(t, s, `{"name":"test"}`)
	ask := func(history, opts, status string, cached bool) {
		t.Helper()
		w := withKey(s, token, "POST", route, `{"messages":[`+history+`],"prompt_cache_key":"thread"`+opts+`}`)
		if w.Code != 200 || w.Result().Header.Get("X-Kiro-Session") != status || strings.Contains(w.Body.String(), "private-id-") || strings.Contains(w.Body.String(), `"cached_tokens":80`) != cached {
			t.Fatalf("session response: %d %s %s", w.Code, w.Result().Header.Get("X-Kiro-Session"), w.Body)
		}
	}
	ask(initialHistory, `,"stream":true`, "new", false)
	ask(continuedHistory, "", "reused", true)
	third := continuedHistory + `,{"role":"assistant","content":[{"type":"text","text":"ok!"}]},{"role":"user","content":"more"}`
	ask(third, `,"stream":true,"stream_options":{"include_usage":true}`, "reused", true)
	for i, want := range []string{"follow up", "more"} {
		req := backend.calls[i+1]
		if req.Resume.ID != "private-id-1" || len(req.Delta) != 1 || req.Delta[0] != acp.Text(want) || !strings.Contains(req.Prompt[0].Text, "rules") {
			t.Fatalf("wrong delta or missing fallback: %+v", req)
		}
	}
	ask(third, ``, "new", false) // regeneration must not append to an advanced branch
	k := s.keys.keys[id]
	if k.Totals.Requests != 4 || k.Totals.ReusedSessions != 2 || k.Totals.CachedTokens != 160 || k.Totals.CacheInputTokens != 200 || k.ByModel[acp.DefaultModel] != k.Totals || k.Recent[0].ReusedSessions != 0 {
		t.Fatalf("unknown cache observations must not dilute measured rates: %+v", k.Totals)
	}
}

func askSession(t *testing.T, s *Server, history, opts, header string, scope keyScope, account string) acp.Request {
	t.Helper()
	var req chatRequest
	if err := json.Unmarshal([]byte(`{"messages":[`+history+`]`+opts+`}`), &req); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	turn, err := req.prompt(ctx)
	if err != nil {
		t.Fatal(err)
	}
	turn.OnSession = func(bool) {}
	_, err = s.chatSession(ctx, http.Header{"X-Session-Id": {header}}, scope, account, &req, turn, func(string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	calls := s.backend.(*sessionBackend).calls
	return calls[len(calls)-1]
}

func TestSessionBranchIsolation(t *testing.T) {
	backend := &sessionBackend{}
	s := New(backend, "secret", time.Minute, 2)
	ask := func(history, opts, header string, scope keyScope, account string) string {
		t.Helper()
		return askSession(t, s, history, opts, header, scope, account).Resume.ID
	}
	scope := keyScope{id: "key", generation: "v1"}
	hint := strings.Repeat("a", 4096)
	ask(initialHistory, "", hint, scope, "one")
	for _, changed := range []string{
		strings.Replace(continuedHistory, "rules", "changed", 1), strings.Replace(continuedHistory, "question", "edit", 1), strings.Replace(continuedHistory, "ok!", "edited answer", 1), initialHistory,
	} {
		if got := ask(changed, "", hint, scope, "one"); got != "" {
			t.Fatal("edited history loaded")
		}
	}
	for _, opts := range []string{`,"model":"other"`, `,"reasoning_effort":"high"`, `,"temperature":1`, `,"user":"other"`, `,"prompt_cache_key":"other"`, `,` + tools} {
		if got := ask(continuedHistory, opts, hint, scope, "one"); got != "" {
			t.Fatal("configuration crossed", opts)
		}
	}
	for _, other := range []keyScope{{id: "key2", generation: "v1"}, {id: "key", generation: "v2"}, {id: "key", generation: "v1", adminTest: true}} {
		if got := ask(continuedHistory, "", hint, other, "one"); got != "" {
			t.Fatal("crossed identity")
		}
	}
	if ask(continuedHistory, "", hint+"other", scope, "one") != "" || ask(continuedHistory, "", hint, scope, "two") != "" || ask(continuedHistory, "", hint, scope, "one") == "" {
		t.Fatal("hint or account isolation")
	}
}

func TestStoppedTurnNotResumed(t *testing.T) {
	backend := &sessionBackend{}
	s := New(backend, "secret", time.Minute, 2)
	request(s, "POST", route, `{"messages":[`+initialHistory+`],"stop":"!"}`)
	request(s, "POST", route, `{"messages":[`+continuedHistory+`]}`)
	if len(backend.calls) != 2 || backend.calls[1].Resume.ID != "" {
		t.Fatal("interrupted branch was reused")
	}
}

func TestSessionCacheExclusiveAndBounded(t *testing.T) {
	var cache sessionCache
	now := time.Now()
	key := sha256.Sum256([]byte("branch"))
	handle := acp.Session{ID: "id"}
	cache.put(key, handle, now)
	var loaded atomic.Int32
	done := make(chan bool, 16)
	for range cap(done) {
		go func() {
			if cache.take(key, now).ID != "" {
				loaded.Add(1)
			}
			done <- true
		}()
	}
	for range cap(done) {
		<-done
	}
	if loaded.Load() != 1 {
		t.Fatal("parallel requests shared a mutable handle")
	}
	cache.put(key, handle, now)
	if cache.take(key, now.Add(sessionTTL)).ID != "" {
		t.Fatal("expired handle loaded")
	}
	cache.put(key, handle, now)
	for i := 0; i < maxSessions; i++ {
		cache.put(sha256.Sum256([]byte(fmt.Sprint(i))), acp.Session{ID: fmt.Sprint(i)}, now.Add(time.Second))
	}
	if len(cache.entries) != maxSessions || cache.take(key, now).ID != "" {
		t.Fatal("oldest handle was not evicted")
	}
}
