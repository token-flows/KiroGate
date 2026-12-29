package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kiroacp/internal/accounts"
)

func TestAdminRoutes(t *testing.T) {
	mux := New(chatFunc(nil), "proxy", time.Minute, 1)
	if w := request(mux, "GET", "/admin", ""); w.Code != 404 {
		t.Fatal("admin must be opt-in")
	}
	path := filepath.Join(t.TempDir(), "accounts.json")
	data := `{"active":"one","accounts":[{"ID":"one","Email":"one@example.org","RefreshToken":"private-refresh","ClientSecret":"private-client","accessToken":"private-access","idToken":"private-id","expiresAt":"2099-01-15T11:22:33Z","apiRegion":"invalid"}]}`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := accounts.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := RegisterAdmin(mux, "secret", store, filepath.Join(t.TempDir(), "concurrency.json")); err != nil {
		t.Fatal(err)
	}
	for _, route := range []string{"/admin", "/admin.js", "/admin/playground.js", "/admin/keys.js"} {
		w := request(mux, "GET", route, "")
		if w.Code != 200 || w.Header().Get("Content-Security-Policy") == "" || w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "one@example.org") {
			t.Fatalf("admin page %s: %d", route, w.Code)
		}
	}
	for _, route := range []struct{ method, path string }{
		{"GET", "/admin/accounts"}, {"POST", "/admin/accounts/import"}, {"POST", "/admin/accounts/cli/activate"}, {"DELETE", "/admin/accounts/one"},
		{"GET", "/admin/concurrency"}, {"PUT", "/admin/concurrency"}, {"DELETE", "/admin/concurrency"},
		{"GET", "/admin/accounts/one/balance"}, {"GET", "/admin/accounts/one/models"},
		{"GET", "/admin/config/load-balancing"}, {"PUT", "/admin/config/load-balancing"}, {"PUT", "/admin/accounts/one/policy"},
		{"GET", "/admin/playground/one/models"}, {"POST", "/admin/playground/one/chat/completions"},
	} {
		r := httptest.NewRequest(route.method, route.path, nil)
		r.Header.Set("Authorization", "Bearer proxy")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("proxy key accepted for %s", route.path)
		}
	}
	if w := request(mux, "GET", "/v1/models", ""); w.Code != 401 {
		t.Fatal("admin key must not grant proxy access")
	}
	for _, action := range []string{"balance", "models"} {
		for id, status := range map[string]int{"one": 502, "unknown": 404, "cli": 404} {
			w := request(mux, "GET", "/admin/accounts/"+id+"/"+action, "")
			if w.Code != status || strings.Contains(w.Body.String(), "private-") || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("%s on %s: %d %s", action, id, w.Code, w.Body)
			}
		}
	}
	const endpoint = "/admin/accounts/import"
	for _, test := range []struct {
		body string
		code int
		want string
	}{
		{`{"accounts":[{"credentials":{"refreshToken":"private-refresh"}},{}]}`, 200, `"status":"duplicate"`},
		{`{`, 400, "invalid_import"}, {strings.Repeat("x", 2<<20+1), 413, "request_too_large"},
	} {
		w := request(mux, "POST", endpoint, test.body)
		if w.Code != test.code || !strings.Contains(w.Body.String(), test.want) || strings.Contains(w.Body.String(), "private-") {
			t.Errorf("unexpected import status %d: %s", w.Code, w.Body)
		}
	}
	for _, test := range []struct{ method, path, want string }{
		{"GET", "/admin/accounts", `"active":"one"`},
		{"GET", "/admin/accounts", `"expiresAt":"2099-01-15T11:22:33Z"`},
		{"POST", "/admin/accounts/cli/activate", `"active":""`},
		{"POST", "/admin/accounts/one/activate", `"active":"one"`},
		{"DELETE", "/admin/accounts/one", `"accounts":[]`},
	} {
		w := request(mux, test.method, test.path, "")
		if w.Code != 200 || !strings.Contains(w.Body.String(), test.want) || strings.Contains(w.Body.String(), "private-") || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: %d %s", test.path, w.Code, w.Body)
		}
	}
	if w := request(mux, "POST", "/admin/accounts/one/activate", ""); w.Code != 404 {
		t.Fatal("selected deleted account")
	}
}

func TestPlayground(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accounts.json")
	data := `{"active":"one","accounts":[
		{"id":"one","refreshToken":"private-one"},
		{"id":"two","refreshToken":"private-two","accessToken":"private-access","expiresAt":"2099-01-01T00:00:00Z"}
	]}`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := accounts.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	const base = "/admin/playground/"
	const body = `{"model":"other","stream":true,"messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"hi"},{"role":"user","content":"again"}]}`
	backend := chatFunc(func(ctx context.Context, model, prompt string, emit func(string) error) (string, error) {
		if model != "other" || !strings.Contains(prompt, `"role":"assistant","content":"hi"`) || !strings.Contains(prompt, "again") {
			t.Fatal("playground lost model or history")
		}
		login := store.Session(ctx)
		if login == nil {
			return "end_turn", emit("CLI")
		}
		token, err := login()
		if err != nil || token.AccessToken != "private-access" {
			t.Fatal("playground used the wrong account")
		}
		return "end_turn", emit("imported")
	})
	s := New(backend, "proxy", time.Minute, 1)
	if w := request(s, "GET", base+"cli/models", ""); w.Code != 404 {
		t.Fatal("playground must be opt-in")
	}
	if err := RegisterAdmin(s, "secret", store, filepath.Join(t.TempDir(), "concurrency.json")); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"cli": "CLI", "two": "imported"} {
		if w := request(s, "GET", base+id+"/models", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"id":"other"`) {
			t.Fatalf("model discovery failed: %d %s", w.Code, w.Body)
		}
		w := request(s, "POST", base+id+"/chat/completions", body)
		if w.Code != 200 || !w.Flushed || !strings.Contains(w.Body.String(), want) || !strings.Contains(w.Body.String(), "[DONE]") || strings.Contains(w.Body.String(), "private-") {
			t.Fatalf("bad playground response: %d %s", w.Code, w.Body)
		}
	}
	if w := request(s, "POST", base+"missing/chat/completions", body); w.Code != 404 {
		t.Fatal("missing test account must not fall back to the active identity")
	}
	if id, _ := store.List(); id != "one" {
		t.Fatal("testing switched the proxy identity")
	}
	if !s.acquire() {
		t.Fatal("playground leaked a proxy slot")
	}
	defer s.release()
	if w := request(s, "POST", base+"two/chat/completions", body); w.Code != 429 {
		t.Fatal("playground bypassed concurrency limit")
	}
	if w := request(s, "GET", "/admin/accounts", ""); w.Code != 200 {
		t.Fatal("management should still work while the proxy is busy")
	}
}
