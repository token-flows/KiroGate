package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"slices"
	"strings"
	"time"
)

const (
	Priority = "priority"
	Balanced = "balanced"
	maxSlots = 20
)

var (
	ErrPolicy      = errors.New("账号策略无效：保留比例应小于 100%，积分不能为负数")
	ErrDisabled    = errors.New("账号已禁用，请检查账号状态")
	ErrUnavailable = errors.New("没有可用的绑定账号")
	ErrBusy        = errors.New("账号达到请求频率或并发上限")
	ErrDepleted    = errors.New("账号积分用尽或已达到保留底线")
	ErrRevoked     = errors.New("刷新令牌已失效，请重新导入账号")
	ErrBalance     = errors.New("积分查询失败，请稍后重试")
)

func validMode(mode string) bool { return mode == Priority || mode == Balanced }

type Policy struct {
	Priority       uint32  `json:"priority"`
	MaxRPM         uint32  `json:"maxRpm"`
	ReservePercent float64 `json:"reservePercent"`
	ReserveCredits float64 `json:"reserveCredits"`
	Disabled       bool    `json:"disabled"`
}

func (p Policy) valid() bool {
	return p.ReservePercent >= 0 && p.ReservePercent < 100 && p.ReserveCredits >= 0
}

func (p Policy) floor(limit float64) float64 {
	return max(p.ReserveCredits, p.ReservePercent*limit/100)
}

type Status struct {
	Health        string     `json:"health"`
	Reason        string     `json:"disabledReason,omitempty"`
	SuccessCount  int        `json:"successCount"`
	FailureCount  int        `json:"failureCount"`
	ThrottleCount int        `json:"throttleCount"`
	InFlight      int        `json:"inFlight"`
	RPM           int        `json:"rpm"`
	LastUsedAt    *time.Time `json:"lastUsedAt,omitempty"`
	QuotaReset    *time.Time `json:"quotaReset,omitempty"`
}

type activity struct {
	Status
	starts       []time.Time
	lastThrottle time.Time
	bias         int
	models       map[string]bool
	modelsUntil  time.Time
	fromACP      bool
	balanceState
}

type binding struct {
	id        string
	seen      time.Time
	throttles int
}

type scheduler struct {
	runtime map[string]*activity
	sticky  map[string]binding
	cursor  uint64
}

func (p *scheduler) forID(id string) *activity {
	if p.runtime[id] == nil {
		p.runtime[id] = &activity{}
	}
	return p.runtime[id]
}

func (p *scheduler) forget(id string) {
	for key, b := range p.sticky {
		if b.id == id {
			delete(p.sticky, key)
		}
	}
}

func (p *scheduler) remember(key, id string, now time.Time) {
	if key == "" {
		return
	}
	b := p.sticky[key]
	if b.id != id || now.Sub(b.seen) >= time.Hour {
		b = binding{id: id}
	}
	b.seen = now
	p.sticky[key] = b
	if len(p.sticky) > 10_000 {
		oldest := key
		for k, entry := range p.sticky {
			if now.Sub(entry.seen) >= time.Hour {
				delete(p.sticky, k)
			} else if entry.seen.Before(p.sticky[oldest].seen) {
				oldest = k
			}
		}
		if len(p.sticky) > 10_000 {
			delete(p.sticky, oldest)
		}
	}
}

// RestoreAffinity seeds only routing preferences on startup. choose still
// enforces the live binding, model, health, reserve and capacity filters.
func (s *Store) RestoreAffinity(hint, id string, seen time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if previous, ok := s.pool.sticky[hint]; ok && !seen.After(previous.seen) {
		return
	}
	if hint != "" && s.index(id) >= 0 && time.Since(seen) < time.Hour {
		s.pool.remember(hint, id, seen)
	}
}

func (s *Store) Mode() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data.Mode
}

func (s *Store) SetMode(mode string) error {
	if !validMode(mode) {
		return ErrPolicy
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.data
	next.Mode = mode
	if err := s.save(next); err != nil {
		return err
	}
	s.pool.cursor = 0
	return nil
}

// Caller holds mu. If the pool is entirely unavailable, retain its selection
// rather than interpreting an empty active ID as permission to use the CLI.
func (s *Store) reselect(next *state) {
	var best *credential
	now := time.Now()
	for i := range next.Accounts {
		c := &next.Accounts[i]
		if s.status(*c, now).Reason == "" && (best == nil || c.Priority < best.Priority) {
			best = c
		}
	}
	if best != nil {
		next.Active = best.ID
	}
}

// UpdatePolicy applies a partial change under the same lock as token rotation.
func (s *Store) UpdatePolicy(id string, data []byte) error {
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil || len(fields) == 0 {
		return ErrPolicy
	}
	for field, value := range fields {
		if !slices.Contains([]string{"priority", "maxRpm", "reserveCredits", "reservePercent", "disabled", "reset"}, field) || string(value) == "null" {
			return ErrPolicy
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.index(id)
	if i < 0 {
		return ErrNotFound
	}
	next := s.data
	next.Accounts = slices.Clone(next.Accounts)
	c := &next.Accounts[i]
	previous := c.Policy
	change := struct {
		Policy
		Reset bool `json:"reset"`
	}{Policy: previous}
	if json.Unmarshal(data, &change) != nil || !change.valid() {
		return ErrPolicy
	}
	c.Policy = change.Policy
	if (change.Reset || previous.Disabled && !c.Disabled) && c.Blocked != "quota" {
		c.Blocked, c.QuotaReset = "", nil
	}
	if next.Active != "" && (c.Priority != previous.Priority || c.Disabled && next.Active == id) {
		s.reselect(&next)
	}
	if err := s.save(next); err != nil {
		return err
	}
	if change.Reset || previous.Disabled != c.Disabled {
		a := s.pool.forID(id)
		a.FailureCount, a.bias = 0, 0
		a.lastThrottle = time.Time{}
		s.pool.forget(id)
	}
	return nil
}

// Called under Store.mu. Time-based gates are evaluated on reads as well as
// dispatch, so an idle account recovers without a background ticker.
func (s *Store) status(c credential, now time.Time) Status {
	a := s.pool.forID(c.ID)
	for len(a.starts) > 0 && now.Sub(a.starts[0]) >= time.Minute {
		a.starts = a.starts[1:]
	}
	status := a.Status
	status.RPM = len(a.starts)
	status.Health = "healthy"
	switch {
	case c.Disabled:
		status.Reason = "manual"
	case c.Blocked != "" && (c.QuotaReset == nil || now.Before(*c.QuotaReset)):
		status.Reason, status.QuotaReset = c.Blocked, c.QuotaReset
	case a.reached(c.Policy, now):
		reset := a.resetAt
		status.Reason, status.QuotaReset = "reserve", &reset
	}
	if status.Reason != "" {
		status.Health = "disabled"
		return status
	}
	total := a.SuccessCount + a.ThrottleCount
	rate := float64(a.ThrottleCount) / float64(max(1, total))
	recent := total >= 5 && now.Sub(a.lastThrottle) < 10*time.Minute
	switch {
	case recent && now.Sub(a.lastThrottle) < 2*time.Minute && rate > 0.5:
		status.Health = "unhealthy"
	case a.FailureCount >= 2 || (recent && rate > 0.3):
		status.Health = "degraded"
	case a.FailureCount == 1 || (recent && rate > 0.15):
		status.Health = "warning"
	}
	return status
}

// Session/new is authoritative for this gateway, even when an IDE catalog
// returned a different set. Never issue an additional CLI process per account.
func (s *Store) ObserveModels(ctx context.Context, models []string) {
	if id, ok := ctx.Value(sessionAccountKey{}).(string); ok && id != "" {
		s.observeModels(id, models, true)
	}
}

func (s *Store) observeModels(id string, models []string, fromACP bool) {
	if len(models) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.index(id) < 0 {
		return
	}
	a := s.pool.forID(id)
	if !fromACP && a.fromACP && time.Now().Before(a.modelsUntil) {
		return
	}
	a.models = make(map[string]bool, len(models))
	for _, m := range models {
		a.models[strings.ToLower(m)] = true
	}
	a.modelsUntil, a.fromACP = time.Now().Add(30*time.Minute), fromACP
}

// Route is a request-local snapshot. Allowed is an API key whitelist, never
// a preference. CLI participates only when explicitly selected or bound.
type Route struct {
	Allowed []string
	Tried   []string
	Session string
	Model   string // empty for GET /models (no RPM or round-robin consumption)
}

type candidate struct {
	id          string
	priority    uint32
	bias        int
	unhealthy   bool
	unsupported bool
}

func (s *Store) candidates(r Route, now time.Time) ([]candidate, error) {
	var pool []candidate
	var matched, failed, depleted, busy int
	model := strings.ToLower(r.Model)
	consider := func(c credential) {
		if slices.Contains(r.Tried, c.ID) || len(r.Allowed) != 0 && !slices.Contains(r.Allowed, c.ID) {
			return
		}
		matched++
		a := s.pool.forID(c.ID)
		status := s.status(c, now)
		switch status.Reason {
		case "failures":
			failed++
			return
		case "reserve":
			if !a.needsBalance(c.Policy, now) {
				depleted++
				return
			}
		case "quota":
			depleted++
			return
		case "":
		default:
			return
		}
		if a.InFlight >= maxSlots || (model != "" && c.MaxRPM > 0 && status.RPM >= int(c.MaxRPM)) {
			busy++
			return
		}
		bias := a.bias
		if now.Sub(a.lastThrottle) >= 2*time.Minute {
			bias = 0
		}
		unsupported := model != "" && model != "auto" && model != "kiro-default" && now.Before(a.modelsUntil) && !a.models[model]
		pool = append(pool, candidate{c.ID, c.Priority, bias, status.Health == "unhealthy", unsupported})
	}
	if len(r.Allowed) > 0 || s.data.Active != "" {
		for _, c := range s.data.Accounts {
			consider(c)
		}
	}
	if len(r.Allowed) == 0 && s.data.Active == "" || slices.Contains(r.Allowed, "cli") {
		consider(credential{ID: "cli"})
	}
	if len(pool) > 0 {
		return pool, nil
	}
	switch {
	case busy > 0:
		return nil, ErrBusy
	case depleted > 0:
		return nil, ErrDepleted
	case matched == 0 && len(r.Allowed) > 0:
		return nil, ErrUnavailable
	case failed > 0 && len(r.Allowed) == 0 && len(r.Tried) == 0:
		// Self-heal a pool disabled by transient failures only. Never undo
		// manual disables, revoked credentials, or quota protection.
		for i := range s.data.Accounts {
			c := &s.data.Accounts[i]
			if !c.Disabled && c.Blocked == "failures" {
				c.Blocked = ""
				s.pool.forID(c.ID).FailureCount = 0
			}
		}
		s.saveRoutingState()
		return s.candidates(r, now)
	default:
		return nil, ErrDisabled
	}
}

// prefer removes less suitable candidates only when a better one exists.
func prefer(pool []candidate, keep func(candidate) bool) []candidate {
	if !slices.ContainsFunc(pool, keep) {
		return pool
	}
	return slices.DeleteFunc(pool, func(c candidate) bool { return !keep(c) })
}

func (s *Store) choose(r Route, now time.Time) (string, error) {
	pool, err := s.candidates(r, now)
	if err != nil {
		return "", err
	}
	pool = prefer(pool, func(c candidate) bool { return !c.unsupported })
	pool = prefer(pool, func(c candidate) bool { return !c.unhealthy })
	b, hit := s.pool.sticky[r.Session]
	if hit && now.Sub(b.seen) < time.Hour && slices.ContainsFunc(pool, func(c candidate) bool {
		return c.id == b.id && !c.unhealthy && !c.unsupported
	}) {
		s.pool.remember(r.Session, b.id, now)
		return b.id, nil
	}
	if s.data.Mode == Priority {
		// Unrestricted traffic keeps the administrator's current account;
		// a bound pool chooses the lowest priority number on every miss.
		if len(r.Allowed) == 0 {
			pool = prefer(pool, func(c candidate) bool { return c.id == s.data.Active && c.bias == 0 })
		}
		priority := pool[0].priority
		for _, c := range pool {
			priority = min(priority, c.priority)
		}
		pool = prefer(pool, func(c candidate) bool { return c.priority == priority })
	}
	bias := pool[0].bias
	for _, c := range pool {
		bias = min(bias, c.bias)
	}
	pool = prefer(pool, func(c candidate) bool { return c.bias == bias })
	id := pool[s.pool.cursor%uint64(len(pool))].id
	if r.Model != "" && len(pool) > 1 {
		s.pool.cursor++
	}
	if !hit || now.Sub(b.seen) >= time.Hour || !slices.Contains(r.Tried, b.id) || b.throttles == 0 {
		s.pool.remember(r.Session, id, now)
	}
	return id, nil
}

// Acquire selects and reserves a slot under the same mutex, but does not
// hold the mutex across balance checks, token refresh or the ACP call.
func (s *Store) Acquire(ctx context.Context, r Route) (context.Context, string, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		s.mu.Lock()
		id, err := s.choose(r, time.Now())
		if err != nil {
			s.mu.Unlock()
			return nil, "", err
		}
		a := s.pool.forID(id)
		if i := s.index(id); i >= 0 && a.needsBalance(s.data.Accounts[i].Policy, time.Now()) {
			s.mu.Unlock()
			_, _ = s.balance(ctx, id, false)
			continue
		}
		a.InFlight++
		if r.Model != "" {
			a.starts = append(a.starts, time.Now())
		}
		s.mu.Unlock()
		pinned := id
		if id == "cli" {
			pinned = ""
		}
		return context.WithValue(ctx, sessionAccountKey{}, pinned), id, nil
	}
}

type Outcome int

const (
	Neutral Outcome = iota
	Success
	AuthFailure
	Revoked
	Throttled
	Quota
)

func (s *Store) saveRoutingState() {
	if err := s.save(s.data); err != nil {
		log.Print("Unable to persist account routing state")
	}
}

// Finish must be called exactly once for each acquired attempt, including
// cancellations and failures after the first byte of a streamed response.
func (s *Store) Finish(r Route, id string, outcome Outcome, credits *float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.pool.runtime[id]
	if a == nil {
		return // account removed while in flight
	}
	a.InFlight--
	now := time.Now().UTC()
	if credits != nil && (a.known || a.refreshing != nil) {
		a.delta += *credits
	}
	if r.Model != "" && outcome != Neutral {
		a.LastUsedAt = &now
	}
	b, bound := s.pool.sticky[r.Session]
	switch outcome {
	case Success:
		a.FailureCount, a.bias = 0, 0
		if r.Model != "" {
			a.SuccessCount++
		}
		if bound && b.id == id {
			b.throttles = 0
			s.pool.sticky[r.Session] = b
		}
	case Throttled:
		a.bias++
		a.ThrottleCount++
		a.lastThrottle = now
		if bound && b.id == id {
			b.throttles++
			if b.throttles >= 3 {
				delete(s.pool.sticky, r.Session)
			} else {
				s.pool.sticky[r.Session] = b
			}
		}
	case AuthFailure, Revoked, Quota:
		s.pool.forget(id)
		i := s.index(id)
		if i == -1 {
			return
		}
		c := &s.data.Accounts[i]
		if c.Disabled || c.Blocked == "revoked" || (c.Blocked == "failures" && outcome == AuthFailure) {
			return
		}
		if c.QuotaReset != nil && !now.Before(*c.QuotaReset) {
			c.Blocked, c.QuotaReset = "", nil
		}
		switch outcome {
		case Revoked:
			c.Blocked, c.QuotaReset = "revoked", nil
		case Quota:
			c.Blocked = "quota"
			reset := nextReset(a.balance.NextResetAt, now)
			c.QuotaReset = &reset
		case AuthFailure:
			a.FailureCount++
			if a.FailureCount < 3 || c.Blocked != "" {
				return
			}
			c.Blocked = "failures"
		}
		if s.data.Active == id && len(r.Allowed) == 0 {
			s.reselect(&s.data)
		}
		s.saveRoutingState()
	}
}
