package accounts

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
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
	ID            string `json:"id"`
	Email         string `json:"email,omitempty"`
	Nickname      string `json:"nickname,omitempty"`
	ImportHash    string `json:"importHash"`
	RefreshToken  string `json:"refreshToken"`
	ClientID      string `json:"clientId,omitempty"`
	ClientSecret  string `json:"clientSecret,omitempty"`
	Region        string `json:"region"`
	APIRegion     string `json:"apiRegion,omitempty"`
	TokenEndpoint string `json:"tokenEndpoint,omitempty"`
	Scopes        string `json:"scopes,omitempty"`
}

type state struct {
	Active   string       `json:"active"` // empty selects the original CLI login
	Accounts []credential `json:"accounts"`
}

type Store struct {
	path      string
	client    *http.Client
	importMu  sync.Mutex
	refreshMu sync.Mutex
	mu        sync.Mutex
	data      state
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
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if json.Unmarshal(data, &s.data) != nil || s.data.Accounts == nil || (s.data.Active != "" && s.index(s.data.Active) < 0) {
		return nil, errors.New("invalid Kiro account store")
	}
	seen := make(map[string]bool)
	for _, c := range s.data.Accounts {
		if c.ID == "" || c.ID == "cli" || seen[c.ID] || c.RefreshToken == "" {
			return nil, errors.New("invalid Kiro account record")
		}
		seen[c.ID] = true
	}
	return s, nil
}

// Caller holds mu. Replace the entire file atomically in its own directory.
func (s *Store) save(next state) error {
	dir := filepath.Dir(s.path)
	if os.MkdirAll(dir, 0700) != nil {
		return ErrSave
	}
	f, err := os.CreateTemp(dir, ".accounts-*") // 0600, including during writes
	if err != nil {
		return ErrSave
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(next)
	if err == nil {
		err = f.Sync()
	}
	if f.Close() != nil || err != nil || os.Rename(f.Name(), s.path) != nil {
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
	if len(next.Accounts) == 0 {
		next.Active = c.ID
	}
	next.Accounts = append(next.Accounts, c)
	return s.save(next)
}

type Summary struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Provider string `json:"provider"`
}

func (s *Store) List() (string, []Summary) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows := make([]Summary, 0, len(s.data.Accounts))
	for _, c := range s.data.Accounts {
		name := c.Nickname
		if name == "" {
			name = c.Email
		}
		rows = append(rows, Summary{ID: c.ID, Name: name, Provider: c.Provider})
	}
	return s.data.Active, rows
}

func (s *Store) Activate(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id != "" && s.index(id) < 0 {
		return ErrNotFound
	}
	if id == s.data.Active {
		return nil
	}
	next := s.data
	next.Active = id
	return s.save(next)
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
	}
	return s.save(next)
}

// Session binds one ACP process to one identity, even if an administrator
// switches the active account between two callbacks in the same session.
func (s *Store) Session(ctx context.Context) func() (Token, error) {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	id := s.data.Active
	s.mu.Unlock()
	if id == "" {
		return nil
	}
	return func() (Token, error) { return s.token(ctx, id) }
}

func (s *Store) token(ctx context.Context, id string) (Token, error) {
	// Concurrent ACP requests must not redeem the same rotating token twice.
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	s.mu.Lock()
	i := s.index(id)
	if i < 0 {
		s.mu.Unlock()
		return Token{}, ErrNotFound
	}
	c := s.data.Accounts[i]
	s.mu.Unlock()
	if c.AccessToken != "" && time.Until(c.ExpiresAt) > 5*time.Minute {
		return c.Token, nil
	}
	if err := s.refresh(ctx, &c); err != nil {
		return Token{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	i = s.index(id)
	if i < 0 {
		return Token{}, ErrNotFound
	}
	// Keep the rotated token in memory even on disk errors; the old one may
	// already be invalid. Subsequent writes will include the new credentials.
	s.data.Accounts[i] = c
	if err := s.save(s.data); err != nil {
		return Token{}, err
	}
	return c.Token, nil
}
