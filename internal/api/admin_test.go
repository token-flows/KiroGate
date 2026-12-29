package api

import (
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
	for _, route := range []string{"/admin", "/admin.js"} {
		w := request(mux, "GET", route, "")
		if w.Code != 200 || w.Header().Get("Content-Security-Policy") == "" || w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "one@example.org") {
			t.Fatalf("admin page %s: %d", route, w.Code)
		}
	}
	for _, route := range []struct{ method, path string }{
		{"GET", "/admin/accounts"}, {"POST", "/admin/accounts/import"}, {"POST", "/admin/accounts/cli/activate"}, {"DELETE", "/admin/accounts/one"},
		{"GET", "/admin/concurrency"}, {"PUT", "/admin/concurrency"}, {"DELETE", "/admin/concurrency"},
		{"GET", "/admin/accounts/one/balance"}, {"GET", "/admin/accounts/one/models"},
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
