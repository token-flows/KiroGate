package accounts

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testPool(t *testing.T) *Store {
	t.Helper()
	s := testStore(t, func(*http.Request) (*http.Response, error) {
		t.Fatal("unexpected account query")
		return nil, nil
	})
	s.data.Active = "a"
	for _, id := range []string{"a", "b", "c"} {
		s.data.Accounts = append(s.data.Accounts, credential{ID: id, RefreshToken: "refresh-" + id, Region: "us-east-1",
			Token: Token{AccessToken: id, ExpiresAt: time.Now().Add(time.Hour)}})
	}
	return s
}

func pick(t *testing.T, s *Store, r Route, result Outcome) string {
	t.Helper()
	ctx, id, err := s.Acquire(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Finish(r, id, result, nil)
	get := s.Session(ctx)
	if id == "cli" {
		if get != nil {
			t.Fatal("CLI route started a managed session")
		}
	} else if tok, err := get(); err != nil || tok.AccessToken != id {
		t.Fatal("session not pinned to the chosen identity")
	}
	return id
}

func TestPoolStrategyAndScope(t *testing.T) {
	s := testPool(t)
	if err := s.UpdatePolicy("a", []byte(`{"priority":3,"maxRpm":4}`)); err != nil {
		t.Fatal(err)
	}
	r := Route{Model: "auto"}
	if pick(t, s, r, Success) != "b" || pick(t, s, r, Success) != "b" {
		t.Fatal("unrestricted priority mode did not stick to the highest priority")
	}
	r.Allowed = []string{"a", "b", "c"}
	for _, expected := range []string{"b", "c", "b", "c"} {
		if pick(t, s, r, Success) != expected {
			t.Fatal("equal priorities in a binding should rotate")
		}
	}
	if err := s.SetMode(Balanced); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdatePolicy("b", []byte(`{"disabled":true}`)); err != nil {
		t.Fatal(err)
	}
	s, err := Open(s.path)
	if err != nil {
		t.Fatal(err)
	}
	mode, active, rows := s.Snapshot()
	if mode != Balanced || active != "c" || rows[0].Priority != 3 || rows[0].MaxRPM != 4 || rows[1].Reason != "manual" {
		t.Fatalf("lost policy after restart: %s %s %+v", mode, active, rows)
	}
	for _, expected := range []string{"a", "c", "a", "c"} {
		if pick(t, s, r, Success) != expected {
			t.Fatal("balanced mode must ignore priorities but exclude disabled accounts")
		}
	}
	if err := s.Activate(""); err != nil {
		t.Fatal(err)
	}
	if pick(t, s, Route{Model: "auto"}, Success) != "cli" || pick(t, s, Route{Allowed: []string{"a"}, Model: "auto"}, Success) != "a" {
		t.Fatal("an explicit global CLI selection must not override the key binding")
	}
	if _, _, err := s.Acquire(context.Background(), Route{Allowed: []string{"b"}}); !errors.Is(err, ErrDisabled) {
		t.Fatal("disabled bound account fell back to CLI")
	}
}

func TestStickyModelAndThrottle(t *testing.T) {
	s := testPool(t)
	if err := s.SetMode(Balanced); err != nil {
		t.Fatal(err)
	}
	r := Route{Allowed: []string{"a", "b"}, Session: "thread", Model: "one"}
	if pick(t, s, r, Success) != "a" || pick(t, s, r, Success) != "a" {
		t.Fatal("sticky miss")
	}
	for i := 1; i <= 3; i++ {
		if pick(t, s, r, Throttled) != "a" {
			t.Fatal("one throttle evicted the session too early")
		}
		retry := r
		retry.Tried = []string{"a"}
		if pick(t, s, retry, Success) != "b" {
			t.Fatal("throttled account retried")
		}
	}
	if pick(t, s, r, Success) != "b" {
		t.Fatal("three throttles did not move the session")
	}
	s.observeModels("b", []string{"one"}, true)
	s.observeModels("a", []string{"two"}, true)
	r.Model = "two"
	if pick(t, s, r, Success) != "a" {
		t.Fatal("sticky selection ignored model support")
	}
	r.Allowed = []string{"b"}
	if pick(t, s, r, Success) != "b" {
		t.Fatal("stale sticky entry escaped changed key scope")
	}
	s.pool.sticky[r.Session] = binding{id: "b", seen: time.Now().Add(-61 * time.Minute)}
	r.Allowed, r.Model = nil, "auto"
	s.pool.cursor = 0
	if pick(t, s, r, Success) != "a" {
		t.Fatal("expired entry did not reselect")
	}
}

func TestPoolCapacityAndFailureRecovery(t *testing.T) {
	s := testPool(t)
	if err := s.UpdatePolicy("a", []byte(`{"maxRpm":1}`)); err != nil {
		t.Fatal(err)
	}
	r := Route{Model: "auto", Allowed: []string{"a"}}
	pick(t, s, r, Success)
	if _, _, err := s.Acquire(context.Background(), r); !errors.Is(err, ErrBusy) {
		t.Fatal("RPM gate not enforced")
	}
	s.pool.runtime["a"].starts[0] = time.Now().Add(-time.Minute)
	pick(t, s, r, Success)
	r.Allowed = []string{"b"}
	for range maxSlots {
		if _, _, err := s.Acquire(context.Background(), r); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := s.Acquire(context.Background(), r); !errors.Is(err, ErrBusy) {
		t.Fatal("account concurrency gate not enforced")
	}
	for range maxSlots {
		s.Finish(r, "b", Neutral, nil)
	}
	for range 3 {
		pick(t, s, r, AuthFailure)
	}
	if _, _, err := s.Acquire(context.Background(), r); !errors.Is(err, ErrDisabled) {
		t.Fatal("key pool unexpectedly self-healed")
	}
	if err := s.UpdatePolicy("a", []byte(`{"disabled":true}`)); err != nil {
		t.Fatal(err)
	}
	pick(t, s, Route{Allowed: []string{"c"}}, Revoked)
	s, err := Open(s.path)
	if err != nil {
		t.Fatal(err)
	}
	if pick(t, s, Route{Model: "auto"}, Success) != "b" {
		t.Fatal("global recovery must only clear transient disables")
	}
	_, rows := s.List()
	if rows[0].Reason != "manual" || rows[1].Reason != "" || rows[2].Reason != "revoked" {
		t.Fatalf("unexpected recovery: %+v", rows)
	}
	pick(t, s, r, Quota)
	if _, _, err := s.Acquire(context.Background(), r); !errors.Is(err, ErrDepleted) {
		t.Fatal("monthly quota block missing")
	}
	past := time.Now().Add(-time.Minute)
	s.data.Accounts[1].QuotaReset = &past
	pick(t, s, r, Success)
}

func TestReserveReconciliation(t *testing.T) {
	s := testPool(t)
	var calls atomic.Int32
	s.client.Transport = transport(func(*http.Request) (*http.Response, error) {
		used := 89
		if calls.Add(1) >= 3 {
			used = 90
		}
		return reply(200, fmt.Sprintf(`{"usageBreakdownList":[{"usageLimit":100,"currentUsage":%d}]}`, used)), nil
	})
	if err := s.UpdatePolicy("a", []byte(`{"reservePercent":10,"reserveCredits":5}`)); err != nil {
		t.Fatal(err)
	}
	r := Route{Model: "auto", Allowed: []string{"a"}}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, id, err := s.Acquire(context.Background(), r)
			if err != nil {
				t.Error(err)
				return
			}
			s.Finish(r, id, Success, nil)
		}()
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatal("cold balance was queried repeatedly")
	}
	_, id, err := s.Acquire(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	credit := 1.0
	s.Finish(r, id, Success, &credit)
	for range 2 {
		if _, err := s.Balance(context.Background(), "a"); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.Acquire(context.Background(), r); !errors.Is(err, ErrDepleted) {
			t.Fatal("lagging balance removed reserve protection")
		}
	}
	if s.pool.runtime["a"].delta != 0 || pick(t, s, Route{Model: "auto"}, Success) == "a" {
		t.Fatal("upstream advance double charged or global pool ignored reserve")
	}
	if err := s.UpdatePolicy("a", []byte(`{"reservePercent":0}`)); err != nil {
		t.Fatal(err)
	}
	pick(t, s, r, Success)
}
