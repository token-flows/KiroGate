package api

import (
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kiroacp/internal/acp"
)

func TestSessionStoreContinuation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "sessions.json")
	open := func(key string) *Server {
		t.Helper()
		s := New(&sessionBackend{}, key, time.Minute, 1)
		if err := s.EnableSessionStore(path); err != nil {
			t.Fatal(err)
		}
		return s
	}
	const secret = "private-primary"
	scope := keyScope{id: "key", generation: "private-generation"}
	ask := func(s *Server, history, account string) acp.Request {
		return askSession(t, s, history, `,`+tools, "private-thread", scope, account)
	}
	first := open(secret)
	ask(first, initialHistory, "cli")
	ask(first, initialHistory, "account-a")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("session file not private")
	}
	for _, value := range []string{"question", "rules", "private-generation", "private-primary", "private-thread", "account-a", "ok!", "weather"} {
		if strings.Contains(string(data), value) {
			t.Fatalf("stored raw input: %s", value)
		}
	}
	var rows []storedSession
	if json.Unmarshal(data, &rows) != nil || len(rows) != 1 || rows[0].Turn != 1 || rows[0].ID != "private-id-2" {
		t.Fatal("invalid persisted mapping")
	}
	next := open(secret)
	if ask(next, continuedHistory, "cli").Resume.ID != "" {
		t.Fatal("unverifiable local identity restored")
	}
	turn := ask(next, continuedHistory, "account-a")
	if !turn.KeepAlive || turn.Resume.ID != "private-id-2" || turn.Resume.Turn != 1 || turn.Resume.BridgeName != "kiroacp-0123456789ab" || turn.ResumeAge <= 0 || turn.ResumeAge > time.Minute {
		t.Fatalf("bad resume: %+v", turn.Resume)
	}
	third := continuedHistory + `,{"role":"assistant","content":"ok!"},{"role":"user","content":"next"}`
	if ask(open("rotated"), third, "account-a").Resume.ID != "" {
		t.Fatal("crossed primary key rotation")
	}
	if ask(open(secret), third, "account-a").Resume.Turn != 2 {
		t.Fatal("lost turn number on restart")
	}
	if ask(open(secret), continuedHistory, "account-a").Resume.ID != "" {
		t.Fatal("consumed branch restored again")
	}
}

func TestStoreRestoresBalancedAffinity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	open := func() *Server {
		s, _ := poolServer(t)
		s.backend = &sessionBackend{}
		if err := s.keys.accounts.SetMode("balanced"); err != nil {
			t.Fatal(err)
		}
		if err := s.EnableSessionStore(path); err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	// The second new thread goes to account a. A new scheduler would have
	// selected other instead after restarting the service.
	for _, thread := range []string{"another", "continue"} {
		w := withKey(s, "proxy", "POST", route, `{"messages":[`+initialHistory+`],"prompt_cache_key":"`+thread+`"}`)
		if w.Code != 200 {
			t.Fatal(w.Code)
		}
	}
	if s.keys.keys[primaryID].Recent[0].AccountID != "a" {
		t.Fatal("unexpected initial route")
	}
	s = open()
	w := withKey(s, "proxy", "POST", route, `{"messages":[`+continuedHistory+`],"prompt_cache_key":"continue"}`)
	if w.Code != 200 || w.Header().Get("X-Kiro-Session") != "reused" || s.keys.keys[primaryID].Recent[0].AccountID != "a" {
		t.Fatal("lost balanced affinity on restart")
	}
}

func TestStoreConsumeBeforeDispatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	s := New(nil, "key", time.Minute, 1)
	if err := s.EnableSessionStore(path); err != nil {
		t.Fatal(err)
	}
	key := sha256.Sum256([]byte("private"))
	session := acp.Session{ID: "sid", Turn: 1}
	s.sessions.put(key, session, time.Now())
	// Force a failed atomic save. The unconsumed persisted handle cannot be
	// advanced by a caller who failed to delete it durably.
	s.sessions.path = t.TempDir()
	if s.sessions.take(key, time.Now()).ID != "" {
		t.Fatal("load allowed despite stale snapshot")
	}
	if err := s.EnableSessionStore(path); err != nil || s.sessions.take(key, time.Now()).ID != "sid" {
		t.Fatal("lost unconsumed handle", err)
	}
	if err := s.EnableSessionStore(path); err != nil || s.sessions.take(key, time.Now()).ID != "" {
		t.Fatal("crash during prompt would resurrect session", err)
	}
	s.sessions.put(key, session, time.Now().Add(-2*sessionTTL))
	if err := s.EnableSessionStore(path); err != nil || len(s.sessions.entries) != 0 {
		t.Fatal("expired mapping restored")
	}
	if err := os.WriteFile(path, []byte(`[{"id":"private-value"}]`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.EnableSessionStore(path); err == nil || strings.Contains(err.Error(), "private-value") {
		t.Fatal("unsafe store handling")
	}
}
