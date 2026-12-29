package accounts

import (
	"context"
	"math"
	"time"
)

// The upstream balance can lag the last few completions. Only actual Kiro
// credits (not a key's local billing estimates) reduce the account snapshot.
type balanceState struct {
	known      bool
	balance    Balance
	delta      float64
	synced     time.Time
	resetAt    time.Time
	retryAfter time.Time
	refreshing chan struct{}
}

func nextReset(seconds float64, now time.Time) time.Time {
	if seconds > 0 && seconds < 253402300800 {
		reset := time.Unix(int64(seconds), 0).UTC()
		if reset.After(now) {
			return reset
		}
		return now.Add(10 * time.Minute)
	}
	now = now.UTC()
	return time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, time.UTC)
}

func (a *balanceState) reached(p Policy, now time.Time) bool {
	floor := p.floor(a.balance.UsageLimit)
	return a.known && floor > 0 && now.Before(a.resetAt) && a.balance.Remaining-a.delta <= floor
}

func (a *balanceState) needsBalance(p Policy, now time.Time) bool {
	if p.ReservePercent == 0 && p.ReserveCredits == 0 || now.Before(a.retryAfter) {
		return false
	}
	if !a.known || !now.Before(a.resetAt) {
		return true
	}
	if a.refreshing != nil {
		return false
	}
	remaining := a.balance.Remaining - a.delta
	floor := p.floor(a.balance.UsageLimit)
	if remaining <= floor {
		return now.Sub(a.synced) >= 30*time.Second
	}
	near := remaining-floor <= math.Max(50, a.balance.UsageLimit*0.05)
	age := now.Sub(a.synced)
	return age >= 5*time.Minute || (near && age >= time.Minute) || (a.delta >= 20 && age >= 30*time.Second)
}

func (s *Store) Balance(ctx context.Context, id string) (Balance, error) {
	b, err := s.balance(ctx, id, true)
	if err != nil {
		return Balance{}, err
	}
	// The new baseline can change reserve status after the admin list loaded.
	s.mu.Lock()
	defer s.mu.Unlock()
	if i := s.index(id); i >= 0 {
		status := s.status(s.data.Accounts[i], time.Now())
		b.Routing = &status
	}
	return b, nil
}

func (s *Store) balance(ctx context.Context, id string, force bool) (Balance, error) {
	s.mu.Lock()
	i := s.index(id)
	if i < 0 {
		s.mu.Unlock()
		return Balance{}, ErrNotFound
	}
	a := s.pool.forID(id)
	if wait := a.refreshing; wait != nil {
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return Balance{}, ctx.Err()
		case <-wait:
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.index(id) < 0 {
			return Balance{}, ErrNotFound
		}
		if !a.retryAfter.IsZero() {
			return Balance{}, ErrBalance
		}
		return a.balance, nil
	}
	if !force && !a.needsBalance(s.data.Accounts[i].Policy, time.Now()) {
		result := a.balance
		s.mu.Unlock()
		return result, nil
	}
	a.refreshing = make(chan struct{})
	startedDelta := a.delta
	s.mu.Unlock()

	b, err := s.fetchBalance(ctx, id)
	s.mu.Lock()
	defer s.mu.Unlock()
	close(a.refreshing)
	a.refreshing = nil
	now := time.Now().UTC()
	if s.index(id) < 0 {
		return Balance{}, ErrNotFound
	}
	if err != nil {
		a.retryAfter = now.Add(30 * time.Second)
		return Balance{}, err
	}
	if !a.known || !now.Before(a.resetAt) || (a.balance.NextResetAt > 0 && b.NextResetAt > a.balance.NextResetAt) {
		a.delta = max(0, a.delta-startedDelta)
	} else {
		advance := max(0, b.CurrentUsage-a.balance.CurrentUsage)
		a.delta = max(0, a.delta-advance)
	}
	a.balance, a.known, a.synced, a.retryAfter = b, true, now, time.Time{}
	a.resetAt = nextReset(b.NextResetAt, now)
	return b, nil
}
