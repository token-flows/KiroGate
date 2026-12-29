package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"kiroacp/internal/accounts"
	"kiroacp/internal/acp"
)

type poolBackend struct {
	store *accounts.Store
	calls []string
	fail  error
	text  bool
	paid  bool
}

func (b *poolBackend) identity(ctx context.Context) string {
	if login := b.store.Session(ctx); login != nil {
		token, err := login()
		if err == nil {
			return token.AccessToken
		}
	}
	return "cli"
}

func (b *poolBackend) Models(ctx context.Context) ([]string, error) {
	id := b.identity(ctx)
	b.calls = append(b.calls, id)
	if id == "first" && b.fail != nil {
		return nil, b.fail
	}
	return []string{"auto", "other"}, nil
}

func (b *poolBackend) Chat(ctx context.Context, req acp.Request, emit func(string) error) (acp.Result, error) {
	id := b.identity(ctx)
	b.calls = append(b.calls, id)
	credit := 0.75
	if id == "first" && b.fail != nil {
		if b.text {
			_ = emit("partial")
		}
		if b.paid {
			return acp.Result{Credits: &credit}, b.fail
		}
		return acp.Result{}, b.fail
	}
	return acp.Result{StopReason: "end_turn", Credits: &credit}, emit("ok")
}

func poolServer(t *testing.T) (*Server, *poolBackend) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "accounts.json")
	data := `{"active":"other","accounts":[
		{"id":"other","accessToken":"outside","expiresAt":"2099-01-01T00:00:00Z","refreshToken":"a"},
		{"id":"a","accessToken":"first","expiresAt":"2099-01-01T00:00:00Z","refreshToken":"b"},
		{"id":"b","accessToken":"second","expiresAt":"2099-01-01T00:00:00Z","refreshToken":"c","priority":1}
	]}`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := accounts.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	backend := &poolBackend{store: store}
	s := New(backend, "proxy", time.Minute, 1)
	if err := RegisterAdmin(s, "secret", store, filepath.Join(dir, "concurrency.json")); err != nil {
		t.Fatal(err)
	}
	return s, backend
}

func TestRoutedFailover(t *testing.T) {
	for _, fail := range []error{acp.ErrRateLimit, acp.ErrAuth, acp.ErrQuota, acp.ErrModel, errors.Join(acp.ErrAuth, accounts.ErrRevoked)} {
		s, b := poolServer(t)
		b.fail = fail
		id, token := createKey(t, s, `{"name":"limited","boundCredentialIds":["a","b"],"spendingLimit":1}`)
		w := withKey(s, token, "POST", route, `{`+user+`,"stream":true}`)
		if w.Code != 200 || !slices.Equal(b.calls, []string{"first", "second"}) || strings.Count(w.Body.String(), "[DONE]") != 1 {
			t.Fatalf("%v: calls %v response %d %s", fail, b.calls, w.Code, w.Body)
		}
		key := s.keys.keys[id]
		if key.Totals.Requests != 1 || key.Totals.CreditsNanos != 750000000 || key.Recent[0].AccountID != "b" {
			t.Fatal("failover must charge exactly once against the winning account")
		}
		active, rows := b.store.List()
		if active != "other" || rows[1].InFlight != 0 || rows[2].InFlight != 0 || rows[2].SuccessCount != 1 {
			t.Fatalf("selection leaked into global state or left a slot open: %+v", rows)
		}
	}
}

func TestSelectedAccountIsAdminOnly(t *testing.T) {
	s, b := poolServer(t)
	b.fail = acp.ErrModel
	id, token := createKey(t, s, `{"name":"tester","boundCredentialIds":["a","b"]}`)
	const body = `{` + user + `,"stream":true}`
	w := request(s, "POST", keysPath+"/"+id+"/chat/completions", body)
	if w.Code != 200 || w.Result().Header.Get("X-Kiro-Account-ID") != "b" {
		t.Fatal("admin test must identify the actual account after failover")
	}
	w = withKey(s, token, "POST", route, body)
	if w.Code != 200 || w.Result().Header.Get("X-Kiro-Account-ID") != "" {
		t.Fatal("account ID exposed on public API")
	}
}

func TestNoReplayAndNoScopeEscape(t *testing.T) {
	for _, tc := range []struct {
		text, paid bool
		failure    error
		status     int
	}{
		{true, false, acp.ErrRateLimit, 200},
		{false, true, acp.ErrRateLimit, 429},
		{false, false, acp.ErrEffort, 400},
		{false, false, errors.New("ambiguous transport error"), 502},
	} {
		s, b := poolServer(t)
		b.text, b.paid, b.fail = tc.text, tc.paid, tc.failure
		id, token := createKey(t, s, `{"name":"test","boundCredentialIds":["a","b"]}`)
		w := withKey(s, token, "POST", route, `{`+user+`,"stream":true}`)
		if w.Code != tc.status || !slices.Equal(b.calls, []string{"first"}) || s.keys.keys[id].Totals.Requests != 0 {
			t.Fatalf("unexpected replay or charge: %d, %v", w.Code, b.calls)
		}
	}
	s, b := poolServer(t)
	b.fail = acp.ErrAuth
	id, token := createKey(t, s, `{"name":"bound","boundCredentialIds":["a"]}`)
	if withKey(s, token, "GET", "/v1/models", "").Code != 503 || request(s, "POST", keysPath+"/"+id+"/chat/completions", `{`+user+`}`).Code != 503 || request(s, "POST", "/admin/playground/a/chat/completions", `{`+user+`}`).Code != 503 {
		t.Fatal("single-account request routed outside its binding")
	}
	if !slices.Equal(b.calls, []string{"first", "first", "first"}) {
		t.Fatal(b.calls)
	}
}

func TestPoolAdminAndSession(t *testing.T) {
	s, b := poolServer(t)
	const mode = "/admin/config/load-balancing"
	const policy = "/admin/accounts/a/policy"
	if w := request(s, "GET", mode, ""); !strings.Contains(w.Body.String(), `"mode":"priority"`) {
		t.Fatal("legacy files must default to priority")
	}
	for _, input := range []string{`{}`, `{"priority":-1}`, `{"maxRpm":-2}`, `{"reservePercent":100}`, `{"reserveCredits":-1}`, `{"refreshToken":"untrusted"}`} {
		if w := request(s, "PUT", policy, input); w.Code != 400 {
			t.Fatal("accepted invalid policy", input)
		}
	}
	if request(s, "PUT", mode, `{"mode":"other"}`).Code != 400 || request(s, "PUT", mode, `{"mode":"balanced"}`).Code != 200 || request(s, "PUT", policy, `{"maxRpm":2}`).Code != 200 {
		t.Fatal("failed to set mode / account limit")
	}
	id, token := createKey(t, s, `{"name":"sessions","boundCredentialIds":["a","b"]}`)
	for _, session := range []string{"one", "one", "two", "one"} {
		w := withKey(s, token, "POST", route, `{`+user+`,"prompt_cache_key":"`+session+`"}`)
		if w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	}
	if !slices.Equal(b.calls, []string{"first", "first", "second", "second"}) {
		t.Fatal("sticky routing must yield to RPM", b.calls)
	}
	if request(s, "PUT", keysPath+"/"+id, `{"boundCredentialIds":["a"]}`).Code != 200 || withKey(s, token, "POST", route, `{`+user+`,"prompt_cache_key":"one"}`).Code != 429 {
		t.Fatal("old session escaped a changed binding or RPM cap")
	}
	var req chatRequest
	if err := json.Unmarshal([]byte(`{`+user+`}`), &req); err != nil {
		t.Fatal(err)
	}
	h := http.Header{"X-Session-Id": {"thread"}, "X-Conversation-Id": {"different"}}
	first := sessionHint(h, id, &req)
	req.PromptCacheKey = "thread"
	if first != sessionHint(nil, id, &req) || first == sessionHint(h, primaryID, &req) {
		t.Fatal("wrong session source priority or key isolation")
	}
	req.PromptCacheKey = ""
	first = sessionHint(nil, id, &req)
	if err := json.Unmarshal([]byte(`{"messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"x"},{"role":"user","content":"y"}]}`), &req); err != nil || first != sessionHint(nil, id, &req) {
		t.Fatal("fallback changed across turns")
	}
}
