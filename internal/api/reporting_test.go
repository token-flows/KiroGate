package api

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"kiroacp/internal/accounts"
)

func TestUsageReportingSettings(t *testing.T) {
	dir := t.TempDir()
	open := func(fallback bool) *Server {
		store, err := accounts.Open(filepath.Join(dir, "accounts.json"))
		if err != nil {
			t.Fatal(err)
		}
		s := New(creditsBackend{}, "proxy", time.Minute, 2)
		s.ReportEstimates.Store(fallback)
		if err := RegisterAdmin(s, "secret", store, filepath.Join(dir, "concurrency.json")); err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open(false)
	const path = "/admin/config/usage-reporting"
	check := func(method, body string, enabled, overridden, fallback bool) {
		t.Helper()
		w := request(s, method, path, body)
		var got struct{ Enabled, Overridden, DefaultEnabled bool }
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Enabled != enabled || got.Overridden != overridden || got.DefaultEnabled != fallback || s.ReportEstimates.Load() != enabled {
			t.Fatal(method, w.Code, w.Body.String())
		}
	}
	check("GET", "", false, false, false)
	for _, method := range []string{"GET", "PUT", "DELETE"} {
		if withKey(s, "proxy", method, path, `{"enabled":true}`).Code != 401 {
			t.Fatal("public key changed billing")
		}
	}
	for _, body := range []string{`{}`, `null`, `{"enabled":null}`, `{"enabled":1}`, `{"enabled":"true"}`} {
		if request(s, "PUT", path, body).Code != 400 || s.ReportEstimates.Load() {
			t.Fatal("invalid setting accepted")
		}
	}
	check("PUT", `{"enabled":true}`, true, true, false)
	s = open(false)
	check("GET", "", true, true, false)
	check("PUT", `{"enabled":false}`, false, true, false)
	s = open(true)
	check("GET", "", false, true, true)
	check("DELETE", "", true, false, true)
	if err := os.Mkdir(filepath.Join(dir, "usage-reporting.json"), 0700); err != nil {
		t.Fatal(err)
	}
	if w := request(s, "PUT", path, `{"enabled":false}`); w.Code != 500 || !s.ReportEstimates.Load() {
		t.Fatal("failed write modified active policy")
	}
}
