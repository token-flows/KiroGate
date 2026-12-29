package api

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kiroacp/internal/accounts"
)

const limitRoute = "/admin/concurrency"

func adminServer(t *testing.T, backend Backend, fallback int, path string) *Server {
	t.Helper()
	s := New(backend, "proxy", time.Minute, fallback)
	store, err := accounts.Open(filepath.Join(t.TempDir(), "accounts.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := RegisterAdmin(s, "secret", store, path); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestConcurrencySettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "concurrency.json")
	s := adminServer(t, chatFunc(nil), 4, path)
	check := func(method, body string, limit, fallback int, overridden bool) {
		t.Helper()
		w := request(s, method, limitRoute, body)
		var got struct {
			MaxConcurrency, DefaultConcurrency, Maximum int
			Overridden                                  bool
		}
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.MaxConcurrency != limit || got.DefaultConcurrency != fallback || got.Overridden != overridden || got.Maximum != maxAdminConcurrency || s.MaxConcurrency() != limit {
			t.Fatalf("%s: %d %s", method, w.Code, w.Body)
		}
	}
	check("GET", "", 4, 4, false)
	check("PUT", `{"maxConcurrency":10}`, 10, 4, true)
	for _, bad := range []string{"", `null`, `{}`, `{"maxConcurrency":0}`, `{"maxConcurrency":-1}`, `{"maxConcurrency":129}`, `{"maxConcurrency":1.5}`, `{"maxConcurrency":"2"}`, `{"maxConcurrency":1} {}`, strings.Repeat(" ", 1024) + `{"maxConcurrency":1}`} {
		if w := request(s, "PUT", limitRoute, bad); w.Code != 400 || s.MaxConcurrency() != 10 {
			t.Fatalf("accepted %q: %d", bad, w.Code)
		}
	}
	// A saved override survives restart and a change in the environment.
	s = adminServer(t, chatFunc(nil), 6, path)
	check("GET", "", 10, 6, true)
	check("DELETE", "", 6, 6, false)
	check("DELETE", "", 6, 6, false)
	s = adminServer(t, chatFunc(nil), 4, path)
	check("GET", "", 4, 4, false)
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if w := request(s, "PUT", limitRoute, `{"maxConcurrency":10}`); w.Code != 500 {
		t.Fatalf("save failure: %d", w.Code)
	}
	check("GET", "", 4, 4, false)
}

func TestResizeWithRunningRequests(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	defer close(release)
	backend := chatFunc(func(ctx context.Context, _, _ string, emit func(string) error) (string, error) {
		if err := emit("running"); err != nil {
			return "", err
		}
		started <- struct{}{}
		select {
		case <-release:
			return "end_turn", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	})
	s := adminServer(t, backend, 1, filepath.Join(t.TempDir(), "concurrency.json"))
	proxy := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer proxy")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	done := make(chan *httptest.ResponseRecorder, 2)
	start := func() {
		t.Helper()
		go func() { done <- proxy("POST", route, `{`+user+`,"stream":true}`) }()
		select {
		case <-started:
		case w := <-done:
			t.Fatalf("stream ended early: %d %s", w.Code, w.Body)
		case <-time.After(3 * time.Second):
			t.Fatal("stream never started")
		}
	}
	finish := func() {
		t.Helper()
		select {
		case release <- struct{}{}:
		case <-time.After(3 * time.Second):
			t.Fatal("request interrupted by resize")
		}
		select {
		case w := <-done:
			if w.Code != 200 || !strings.Contains(w.Body.String(), "[DONE]") {
				t.Fatalf("stream failed: %d %s", w.Code, w.Body)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("request did not release slot")
		}
	}
	busy := func() {
		t.Helper()
		w := proxy("GET", "/v1/models", "")
		if w.Code != 429 || w.Header().Get("Retry-After") != "1" {
			t.Fatalf("expected busy: %d", w.Code)
		}
	}
	start()
	busy()
	if w := request(s, "PUT", limitRoute, `{"maxConcurrency":2}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	start()
	busy()
	if w := request(s, "PUT", limitRoute, `{"maxConcurrency":1}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	busy()
	finish()
	busy()
	finish()
	if w := proxy("GET", "/v1/models", ""); w.Code != 200 {
		t.Fatal("slot not released")
	}
}
