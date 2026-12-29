package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"kiroacp/internal/accounts"
	"kiroacp/internal/acp"
)

const keysPath = "/admin/api-keys"

func withKey(h http.Handler, token, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func createKey(t *testing.T, s *Server, policy string) (string, string) {
	t.Helper()
	w := request(s, "POST", keysPath, policy)
	var data struct {
		Key  string
		Item keySummary
	}
	if w.Code != 201 || w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &data) != nil || !strings.HasPrefix(data.Key, keyPrefix) || len(data.Item.ID) != 16 || !data.Item.Enabled {
		t.Fatalf("invalid create result: %d", w.Code)
	}
	return data.Item.ID, data.Key
}

func TestManagedKeyLifecycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "concurrency.json")
	s := adminServer(t, chatFunc(nil), 4, path)
	for _, invalid := range []string{`{}`, `null`, `{"name":" "}`, `{"name":"x","spendingLimit":0}`, `{"name":"x","enabled":null}`, `{"name":"x","limitUnit":"percent"}`, `{"name":"x","digest":"x"}`, `{"name":"x","expiresAt":"soon"}`, `{"name":"x","boundCredentialIds":["missing"]}`} {
		if w := request(s, "POST", keysPath, invalid); w.Code != 400 {
			t.Fatalf("invalid policy accepted: %s", invalid)
		}
	}
	id, token := createKey(t, s, `{"name":"Test","spendingLimit":10,"boundCredentialIds":["cli"]}`)
	item := keysPath + "/" + id
	if w := request(s, "POST", keysPath, `{"name":" test "}`); w.Code != 400 {
		t.Fatal("duplicate name accepted")
	}
	for _, secret := range []string{"proxy", token} {
		for _, route := range []struct{ method, path string }{
			{"GET", keysPath}, {"POST", keysPath}, {"PUT", item}, {"DELETE", item}, {"POST", item + "/rotate"},
			{"GET", item + "/usage"}, {"DELETE", item + "/usage"}, {"GET", item + "/models"}, {"POST", item + "/chat/completions"},
			{"GET", "/admin/accounts"}, {"POST", "/admin/playground/cli/chat/completions"},
		} {
			if w := withKey(s, secret, route.method, route.path, ""); w.Code != 401 {
				t.Fatalf("proxy credential accepted on %s", route.path)
			}
		}
	}
	for _, secret := range []string{token + "x", token[:len(token)-1], keyPrefix + "primary.fake", "secret", ""} {
		if w := withKey(s, secret, "GET", "/v1/models", ""); w.Code != 401 {
			t.Fatal("invalid bearer accepted")
		}
	}
	for _, endpoint := range []string{keysPath, item + "/usage"} {
		w := request(s, "GET", endpoint, "")
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), token) || strings.Contains(w.Body.String(), "digest") {
			t.Fatal("admin list or usage exposed a secret")
		}
	}
	info, err := os.Stat(s.keys.path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("key file is not private")
	}
	data, err := os.ReadFile(s.keys.path)
	if err != nil || strings.Contains(string(data), token) || !strings.Contains(string(data), digestKey(token)) {
		t.Fatal("only the hash and a masked preview may be persisted")
	}
	for _, step := range []struct {
		update string
		code   int
	}{
		{`{"enabled":false}`, 403}, {`{"enabled":true}`, 200},
		{`{"expiresAt":"2001-01-01T00:00:00Z"}`, 403}, {`{"name":"new"}`, 403}, {`{"expiresAt":null}`, 200},
	} {
		if w := request(s, "PUT", item, step.update); w.Code != 200 || !strings.Contains(w.Body.String(), `"spendingLimit":10`) || !strings.Contains(w.Body.String(), `"boundCredentialIds":["cli"]`) {
			t.Fatal("partial edit failed or changed unrelated policy fields")
		}
		if w := withKey(s, token, "GET", "/v1/models", ""); w.Code != step.code {
			t.Fatalf("after %s: %d", step.update, w.Code)
		}
	}
	w := request(s, "POST", item+"/rotate", "")
	var rotated struct{ Key string }
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &rotated) != nil || rotated.Key == token {
		t.Fatal("rotation failed")
	}
	s = adminServer(t, chatFunc(nil), 4, path)
	if withKey(s, token, "GET", "/v1/models", "").Code != 401 || withKey(s, rotated.Key, "GET", "/v1/models", "").Code != 200 {
		t.Fatal("rotated credential did not survive restart")
	}
	if request(s, "DELETE", item, "").Code != 200 || withKey(s, rotated.Key, "GET", "/v1/models", "").Code != 401 {
		t.Fatal("delete did not revoke key")
	}
	if request(s, "DELETE", keysPath+"/primary", "").Code != 403 || withKey(s, "proxy", "GET", "/v1/models", "").Code != 200 {
		t.Fatal("environment key was modified")
	}
}

type meteredBackend struct{ chatFunc }

func (meteredBackend) Chat(_ context.Context, req acp.Request, emit func(string) error) (acp.Result, error) {
	if err := emit("private reply"); err != nil {
		return acp.Result{}, err
	}
	credits := 0.1
	result := acp.Result{StopReason: "end_turn", Model: "claude-opus-4.6", Credits: &credits, Tokens: &acp.Tokens{Prompt: 1000, Completion: 200, Total: 1200}}
	switch req.Model {
	case "broken":
		return result, errors.New("failed")
	case "cancel":
		return result, context.Canceled
	case "claude-sonnet-5":
		result.Credits, result.Model = nil, req.Model
	}
	return result, nil
}

func TestKeySettlement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "concurrency.json")
	s := adminServer(t, meteredBackend{}, 4, path)
	id, token := createKey(t, s, `{"name":"metered","spendingLimit":0.3}`)
	item := keysPath + "/" + id
	for _, model := range []string{"broken", "cancel"} {
		withKey(s, token, "POST", route, `{`+user+`,"model":"`+model+`","stream":true}`)
	}
	withKey(s, token, "POST", route, `{}`)
	withKey(s, token, "GET", "/v1/models", "")
	if s.keys.keys[id].Totals.Requests != 0 {
		t.Fatal("invalid, failed or cancelled turns or model listing charged")
	}
	for _, opts := range []string{"", `,"stream":true`, `,"stream":true,"stream_options":{"include_usage":true}`} {
		w := withKey(s, token, "POST", route, `{`+user+opts+`}`)
		if w.Code != 200 || strings.Contains(w.Body.String(), `"kiro_credits":0.1`) != (!strings.Contains(opts, "stream") || strings.Contains(opts, "include_usage")) {
			t.Fatalf("unexpected completion: %d", w.Code)
		}
	}
	s = adminServer(t, meteredBackend{}, 4, path)
	for _, w := range []*httptest.ResponseRecorder{
		withKey(s, token, "POST", route, `{`+user+`}`), withKey(s, token, "GET", "/v1/models", ""),
		request(s, "POST", item+"/chat/completions", `{`+user+`}`),
	} {
		if w.Code != 403 || !strings.Contains(w.Body.String(), "key_exhausted") {
			t.Fatal("exhaustion lost across restart or test endpoint")
		}
	}
	k := s.keys.keys[id]
	if k.Totals.Requests != 3 || k.Totals.CreditsNanos != 300000000 || k.Totals.CostNanos != 30000000 || k.Totals.EstimatedCredits != 0 || k.ByModel["claude-opus-4.6"] != k.Totals || len(k.Recent) != 3 {
		t.Fatalf("unexpected settlement: %+v", k.Totals)
	}
	data, err := os.ReadFile(s.keys.path)
	if err != nil || strings.Contains(string(data), "private reply") || strings.Contains(string(data), "hello") {
		t.Fatal("prompt or reply persisted")
	}
	if request(s, "DELETE", item+"/usage", "").Code != 200 || s.keys.keys[id].Totals.Requests != 0 || len(s.keys.keys[id].Recent) != 0 {
		t.Fatal("reset failed")
	}
	if request(s, "PUT", item, `{"spendingLimit":0.006,"limitUnit":"usd"}`).Code != 200 {
		t.Fatal("USD limit not saved")
	}
	w := request(s, "POST", item+"/chat/completions", `{`+user+`,"model":"claude-sonnet-5"}`)
	if w.Code != 200 || strings.Contains(w.Body.String(), "kiro_credits") || s.keys.keys[id].Totals.CreditsNanos != 8580000 || s.keys.keys[id].Totals.EstimatedCredits != 1 {
		t.Fatal("missing credits should be estimated internally, never reported as real credits")
	}
	if withKey(s, token, "POST", route, `{`+user+`}`).Code != 403 {
		t.Fatal("USD budget was not enforced")
	}
	if withKey(s, "proxy", "POST", route, `{`+user+`}`).Code != 200 || s.keys.keys[primaryID].Totals.Requests != 1 {
		t.Fatal("primary key should be metered separately")
	}
}

func TestKeyBindingAndConcurrentBudget(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "accounts.json")
	if err := os.WriteFile(path, []byte(`{"active":"a","accounts":[{"id":"a","refreshToken":"a"},{"id":"b","refreshToken":"b","accessToken":"second","expiresAt":"2099-01-01T00:00:00Z"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := accounts.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	var startedFirst atomic.Bool
	backend := chatFunc(func(ctx context.Context, _, _ string, emit func(string) error) (string, error) {
		login := store.Session(ctx)
		if login == nil {
			t.Error("binding fell back to CLI")
		} else if tok, err := login(); err != nil || tok.AccessToken != "second" {
			t.Error("wrong bound account")
		}
		if startedFirst.CompareAndSwap(false, true) {
			close(started)
			<-release
		}
		return "end_turn", emit("ok")
	})
	s := New(backend, "proxy", time.Minute, 3)
	if err := RegisterAdmin(s, "secret", store, filepath.Join(dir, "concurrency.json")); err != nil {
		t.Fatal(err)
	}
	id, token := createKey(t, s, `{"name":"bound","boundCredentialIds":["b"],"spendingLimit":1}`)
	done := make(chan int, 1)
	go func() { done <- withKey(s, token, "POST", route, `{`+user+`}`).Code }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("request did not start")
	}
	busy := withKey(s, token, "POST", route, `{`+user+`}`)
	reset := request(s, "DELETE", keysPath+"/"+id+"/usage", "")
	close(release)
	if busy.Code != 429 || reset.Code != 409 || <-done != 200 {
		t.Fatal("pending turn must protect its budget")
	}
	if k := s.keys.keys[id]; k.Totals.EstimatedTokens != 1 || k.Totals.EstimatedCredits != 1 || k.Totals.InputTokens != 1 || k.Totals.OutputTokens != 1 {
		t.Fatalf("fallback count: %+v", k.Totals)
	}
	if err := store.Delete("b"); err != nil {
		t.Fatal(err)
	}
	if withKey(s, token, "GET", "/v1/models", "").Code != 403 {
		t.Fatal("lost binding silently granted access to another account")
	}
}

func TestKeyUsageSurvivesHistoryLimitAndWriteFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "concurrency.json")
	s := adminServer(t, meteredBackend{}, 4, path)
	id, token := createKey(t, s, `{"name":"history","spendingLimit":10}`)
	for range maxRecent + 1 {
		if w := withKey(s, token, "POST", route, `{`+user+`}`); w.Code != 200 {
			t.Fatal("failed to settle turn")
		}
	}
	s = adminServer(t, meteredBackend{}, 4, path)
	k := s.keys.keys[id]
	if len(k.Recent) != maxRecent || k.Totals.Requests != maxRecent+1 || k.Totals.CreditsNanos != (maxRecent+1)*100000000 {
		t.Fatal("truncating history must not reduce quota usage")
	}
	original := s.keys.path
	s.keys.path = t.TempDir() // atomic rename over a directory must fail
	if w := request(s, "PUT", keysPath+"/"+id, `{"spendingLimit":1,"enabled":false}`); w.Code != 500 {
		t.Fatal("edit reported success without persisting")
	}
	if withKey(s, token, "POST", route, `{`+user+`}`).Code != 200 || !s.keys.dirty {
		t.Fatal("failed edit changed live policy or unsaved charge was discarded")
	}
	if withKey(s, token, "POST", route, `{`+user+`}`).Code != 503 {
		t.Fatal("sub-key accepted during usage storage failure")
	}
	s.keys.path = original
	if withKey(s, token, "POST", route, `{`+user+`}`).Code != 200 || s.keys.dirty {
		t.Fatal("usage storage did not recover")
	}
	s = adminServer(t, meteredBackend{}, 4, path)
	if s.keys.keys[id].Totals.Requests != maxRecent+3 {
		t.Fatal("unexpected totals after storage recovery")
	}
}

func TestModelBilling(t *testing.T) {
	for _, tc := range []struct {
		model      string
		input      int64
		price, ref float64
	}{
		{"claude-opus-4.5", 1000, 0.010, 1.90}, {"claude-opus-5", 1000, 0.010, 2.36},
		{"sonnet-5", 1000, 0.006, 1.43}, {"auto", 1000, 0.006, 1.43}, {"fable-5", 1000, 0.006, 2.36},
		{"haiku-4.5", 1000, 0.002, 1.43}, {"Haiku 5.5", 100000, 0.0101, 1.43},
		{"haiku-5-5", 100001, 0.0505005, 1.43},
	} {
		result := acp.Result{Tokens: &acp.Tokens{Prompt: tc.input, Completion: 200}}
		u := bill(tc.model, nil, nil, tokenCounter{}, result)
		if u.CostNanos != nanos(tc.price) || u.CreditsNanos != nanos(tc.price*tc.ref) || u.EstimatedCredits != 1 {
			t.Errorf("%s: %+v", tc.model, u)
		}
		result.Credits = new(float64)
		if u = bill(tc.model, nil, nil, tokenCounter{}, result); u.CreditsNanos != 0 || u.EstimatedCredits != 0 {
			t.Error("explicit zero must override estimate")
		}
	}
	var stream tokenCounter
	text := strings.Repeat("中文 hello ", 400)
	for _, r := range text {
		stream.append(string(r))
	}
	if stream.count+countBlock(stream.pending) != countText(text) {
		t.Fatal("token count depends on stream chunk boundaries")
	}
}
