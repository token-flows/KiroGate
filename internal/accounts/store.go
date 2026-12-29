package accounts

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"kiroacp/internal/localstate"
)

// Token is the entire _kiro/auth/getAccessToken result. Long-lived credentials
// must never be sent to the CLI, even as part of a diagnostic.
type Token struct {
	AccessToken string    `json:"accessToken"`
	ExpiresAt   time.Time `json:"expiresAt"`
	ProfileARN  string    `json:"profileArn"`
	Provider    string    `json:"provider,omitempty"`
	AuthMethod  string    `json:"authMethod,omitempty"`
}

type credential struct {
	Token
	Policy
	Blocked    string     `json:"blocked,omitempty"`
	QuotaReset *time.Time `json:"quotaReset,omitempty"`

	ID            string `json:"id"`
	Email         string `json:"email,omitempty"`
	Nickname      string `json:"nickname,omitempty"`
	ImportHash    string `json:"importHash"`
	RefreshToken  string `json:"refreshToken"`
	IDToken       string `json:"idToken,omitempty"` // IdC model catalog only, never part of the ACP token
	ClientID      string `json:"clientId,omitempty"`
	ClientSecret  string `json:"clientSecret,omitempty"`
	Region        string `json:"region"`
	APIRegion     string `json:"apiRegion,omitempty"`
	TokenEndpoint string `json:"tokenEndpoint,omitempty"`
	Scopes        string `json:"scopes,omitempty"`

	refreshMu *sync.Mutex // shared by snapshots of this account, not by unrelated accounts
}

type state struct {
	Active   string       `json:"active"` // empty selects the original CLI login
	Mode     string       `json:"loadBalancingMode"`
	Accounts []credential `json:"accounts"`
}

type Store struct {
	path     string
	client   *http.Client
	importMu sync.Mutex
	mu       sync.Mutex
	data     state
	pool     scheduler // protected by mu, never serialized with credentials
}

var (
	ErrNotFound = errors.New("账号不存在")
	ErrSave     = errors.New("账号文件写入失败，请检查目录权限和可用空间")
)

func Open(path string) (*Store, error) {
	s := &Store{path: path, client: &http.Client{
		Timeout:       20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	s.data.Mode = Priority
	s.pool = scheduler{runtime: make(map[string]*activity), sticky: make(map[string]binding)}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		s.data.Accounts = []credential{}
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if json.Unmarshal(data, &s.data) != nil || s.data.Accounts == nil || !validMode(s.data.Mode) || (s.data.Active != "" && s.index(s.data.Active) < 0) {
		return nil, errors.New("invalid Kiro account store")
	}
	seen := make(map[string]bool)
	for _, c := range s.data.Accounts {
		if c.ID == "" || c.ID == "cli" || seen[c.ID] || c.RefreshToken == "" || !c.Policy.valid() {
			return nil, errors.New("invalid Kiro account record")
		}
		seen[c.ID] = true
	}
	return s, nil
}

// Caller holds mu. Replace the entire file atomically in its own directory.
func (s *Store) save(next state) error {
	if err := localstate.SaveJSON(s.path, next); err != nil {
		return ErrSave
	}
	s.data = next
	return nil
}

func (s *Store) index(id string) int {
	return slices.IndexFunc(s.data.Accounts, func(c credential) bool { return c.ID == id })
}

func (s *Store) duplicate(c credential) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, existing := range s.data.Accounts {
		if c.ImportHash == existing.ImportHash || c.RefreshToken == existing.RefreshToken || (c.Email != "" && strings.EqualFold(c.Email, existing.Email)) {
			return true
		}
	}
	return false
}

func (s *Store) add(c credential) error {
	var id [12]byte
	if _, err := rand.Read(id[:]); err != nil {
		return ErrSave
	}
	c.ID = hex.EncodeToString(id[:])
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.data
	if len(next.Accounts) == 0 || (next.Active != "" && c.Priority < next.Accounts[s.index(next.Active)].Priority) {
		next.Active = c.ID
	}
	next.Accounts = append(next.Accounts, c)
	return s.save(next)
}

type Summary struct {
	Policy
	Status
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Provider  string     `json:"provider"`
	ExpiresAt *time.Time `json:"expiresAt,omitempty"` // access token, not subscription
}

func (s *Store) List() (string, []Summary) {
	_, active, rows := s.Snapshot()
	return active, rows
}

func (s *Store) Snapshot() (string, string, []Summary) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	rows := make([]Summary, 0, len(s.data.Accounts))
	for _, c := range s.data.Accounts {
		name := c.Nickname
		if name == "" {
			name = c.Email
		}
		row := Summary{ID: c.ID, Name: name, Provider: c.Provider, Policy: c.Policy, Status: s.status(c, now)}
		if !c.ExpiresAt.IsZero() {
			expiresAt := c.ExpiresAt
			row.ExpiresAt = &expiresAt
		}
		rows = append(rows, row)
	}
	return s.data.Mode, s.data.Active, rows
}

func (s *Store) Activate(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id != "" {
		i := s.index(id)
		if i < 0 {
			return ErrNotFound
		}
		if s.data.Accounts[i].Disabled {
			return ErrDisabled
		}
	}
	next := s.data
	next.Active = id
	if err := s.save(next); err != nil {
		return err
	}
	clear(s.pool.sticky)
	return nil
}

func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.index(id)
	if i < 0 {
		return ErrNotFound
	}
	next := s.data
	next.Accounts = slices.Delete(slices.Clone(next.Accounts), i, i+1)
	if next.Active == id {
		next.Active = ""
		if len(next.Accounts) > 0 {
			// Never fall through to an unrelated CLI identity while the pool exists.
			next.Active = next.Accounts[0].ID
			s.reselect(&next)
		}
	}
	if err := s.save(next); err != nil {
		return err
	}
	delete(s.pool.runtime, id)
	s.pool.forget(id)
	return nil
}

type sessionAccountKey struct{}

func (s *Store) Has(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.index(id) >= 0
}

// Session binds one ACP process to one identity, even if an administrator
// switches the active account between two callbacks in the same session.
func (s *Store) Session(ctx context.Context) func() (Token, error) {
	if s == nil {
		return nil
	}
	id, pinned := ctx.Value(sessionAccountKey{}).(string)
	if !pinned {
		s.mu.Lock()
		id = s.data.Active
		s.mu.Unlock()
	}
	if id == "" {
		return nil
	}
	return func() (Token, error) {
		c, err := s.current(ctx, id)
		return c.Token, err
	}
}

// Balance, model and ACP requests share refreshes. A slow refresh for an
// inactive account must not hold up sessions on a different account.
func (s *Store) current(ctx context.Context, id string) (credential, error) {
	s.mu.Lock()
	i := s.index(id)
	if i < 0 {
		s.mu.Unlock()
		return credential{}, ErrNotFound
	}
	if s.data.Accounts[i].refreshMu == nil {
		s.data.Accounts[i].refreshMu = new(sync.Mutex)
	}
	lock := s.data.Accounts[i].refreshMu
	s.mu.Unlock()

	lock.Lock()
	defer lock.Unlock()
	s.mu.Lock()
	i = s.index(id)
	if i < 0 {
		s.mu.Unlock()
		return credential{}, ErrNotFound
	}
	c := s.data.Accounts[i]
	s.mu.Unlock()
	if c.AccessToken != "" && time.Until(c.ExpiresAt) > 5*time.Minute {
		return c, nil
	}
	if err := s.refresh(ctx, &c); err != nil {
		return credential{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	i = s.index(id)
	if i < 0 {
		return credential{}, ErrNotFound
	}
	// Keep the rotated token in memory even on disk errors; the old one may
	// already be invalid. Subsequent writes will include the new credentials.
	// An administrator can change scheduling policy during the network call.
	live := &s.data.Accounts[i]
	live.Token, live.RefreshToken, live.IDToken = c.Token, c.RefreshToken, c.IDToken
	if err := s.save(s.data); err != nil {
		return credential{}, err
	}
	return c, nil
}
