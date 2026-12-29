package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"kiroacp/internal/accounts"
	"kiroacp/internal/localstate"
)

const (
	primaryID = "primary"
	keyPrefix = "sk-kiro-"
	maxRecent = 50
)

type keyPolicy struct {
	Name               string     `json:"name"`
	Enabled            bool       `json:"enabled"`
	ExpiresAt          *time.Time `json:"expiresAt"`
	SpendingLimit      *float64   `json:"spendingLimit"`
	LimitUnit          string     `json:"limitUnit"`
	BoundCredentialIDs []string   `json:"boundCredentialIds"`
}

func (p keyPolicy) valid() bool {
	return strings.TrimSpace(p.Name) != "" && utf8.RuneCountInString(p.Name) <= 80 &&
		(p.LimitUnit == "credits" || p.LimitUnit == "usd") &&
		(p.SpendingLimit == nil || *p.SpendingLimit >= 1e-9 && *p.SpendingLimit <= 1e9)
}

type keySummary struct {
	keyPolicy
	ID        string     `json:"id"`
	Masked    string     `json:"masked"`
	CreatedAt *time.Time `json:"createdAt,omitempty"`
	LastUsed  *time.Time `json:"lastUsedAt,omitempty"`
	Totals    usage      `json:"usage"`
}

func (k keySummary) status(now time.Time) string {
	switch {
	case !k.Enabled:
		return "disabled"
	case k.ExpiresAt != nil && !now.Before(*k.ExpiresAt):
		return "expired"
	case k.SpendingLimit != nil:
		spent := k.Totals.CreditsNanos
		if k.LimitUnit == "usd" {
			spent = k.Totals.CostNanos
		}
		if spent >= nanos(*k.SpendingLimit) {
			return "exhausted"
		}
	}
	return "active"
}

type charge struct {
	usage
	SessionRef  string    `json:"sessionRef,omitempty"`
	SessionTurn int       `json:"sessionTurn,omitempty"`
	CacheSource string    `json:"cacheSource,omitempty"`
	Model       string    `json:"model"`
	AccountID   string    `json:"accountId,omitempty"`
	At          time.Time `json:"at"`
	Stream      bool      `json:"stream"`
}

// keyRecord is disk-only. Admin responses explicitly select safe fields.
type keyRecord struct {
	keySummary
	Digest  string           `json:"digest,omitempty"`
	ByModel map[string]usage `json:"byModel,omitempty"`
	Recent  []charge         `json:"recent,omitempty"`
}

type keyStore struct {
	mu       sync.Mutex
	path     string
	accounts *accounts.Store
	keys     map[string]keyRecord
	pending  map[string]int
	dirty    bool
}

func openKeys(path string, store *accounts.Store) (*keyStore, error) {
	ks := &keyStore{path: path, accounts: store, keys: make(map[string]keyRecord), pending: make(map[string]int)}
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err == nil && (json.Unmarshal(data, &ks.keys) != nil || ks.keys == nil) {
		return nil, errors.New("invalid API key store")
	}
	for id, k := range ks.keys {
		if id != k.ID || !k.valid() || k.Totals.CreditsNanos < 0 || k.Totals.CostNanos < 0 ||
			(id != primaryID && (len(id) != 16 || len(k.Digest) != sha256.Size*2)) {
			return nil, errors.New("invalid API key record")
		}
	}
	// The deployment key is always controlled by the environment, never the UI.
	primary := ks.keys[primaryID]
	primary.ID = primaryID
	primary.keyPolicy = keyPolicy{Name: "PROXY_API_KEY", Enabled: true, LimitUnit: "credits"}
	ks.keys[primaryID] = primary
	return ks, nil
}

func digestKey(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

func issueSecret(k *keyRecord) (string, error) {
	var raw [40]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	if k.ID == "" {
		k.ID = hex.EncodeToString(raw[:8])
	}
	secret := keyPrefix + k.ID + "." + base64.RawURLEncoding.EncodeToString(raw[8:])
	k.Masked = keyPrefix + k.ID[:5] + "…" + secret[len(secret)-4:]
	k.Digest = digestKey(secret)
	return secret, nil
}

type billingKey struct{}

// Snapshot permissions at admission. Account choice happens later, once
// the model and session are known, and every retry uses the same scope.
type keyScope struct {
	id         string
	generation string // sub-key rotation must invalidate previous session handles
	allowed    []string
	adminTest  bool
}

// Only /v1 may resolve a bearer token to a sub-key. The admin test routes
// pass an ID after separate admin authentication, without recovering a secret.
func (ks *keyStore) admit(w http.ResponseWriter, r *http.Request, id, secret string) (context.Context, bool) {
	ks.mu.Lock()
	defer ks.mu.Unlock()
	k, ok := ks.keys[id]
	if !ok || (secret != "" && (id == primaryID || subtle.ConstantTimeCompare([]byte(k.Digest), []byte(digestKey(secret))) != 1)) {
		if secret == "" {
			writeJSON(w, 404, apiError("invalid_request_error", "key_not_found", "API Key 不存在"))
		} else {
			unauthorized(w)
		}
		return nil, false
	}
	if status := k.status(time.Now()); status != "active" {
		writeJSON(w, 403, apiError("permission_error", "key_"+status, "API key is "+status+"."))
		return nil, false
	}
	scope := keyScope{id: id, generation: k.Digest, allowed: k.BoundCredentialIDs, adminTest: r.PathValue("id") != ""}
	if scope.adminTest {
		scope.generation = digestKey(k.Digest + ":" + bearer(r))
	}
	ctx := context.WithValue(r.Context(), billingKey{}, scope)
	if r.Method == http.MethodPost {
		// The final cost is unknowable before the turn ends. Do not admit a
		// second budgeted request against the same unsettled balance.
		if k.SpendingLimit != nil && ks.pending[id] != 0 {
			w.Header().Set("Retry-After", "1")
			writeJSON(w, 429, apiError("rate_limit_error", "key_busy", "This key has a request awaiting settlement."))
			return nil, false
		}
		if ks.dirty && id != primaryID && ks.save(ks.keys) != nil {
			writeJSON(w, 503, apiError("server_error", "billing_unavailable", "Usage storage unavailable."))
			return nil, false
		}
		ks.pending[id]++
	}
	return ctx, true
}

func (ks *keyStore) serve(w http.ResponseWriter, r *http.Request, id, secret string, next http.HandlerFunc) {
	ctx, ok := ks.admit(w, r, id, secret)
	if !ok {
		return
	}
	if r.Method == http.MethodPost {
		defer ks.release(id)
	}
	next(w, r.WithContext(ctx))
}

func (ks *keyStore) release(id string) {
	ks.mu.Lock()
	defer ks.mu.Unlock()
	ks.pending[id]--
	if ks.pending[id] == 0 {
		delete(ks.pending, id)
	}
}

// Caller holds mu. Admin changes only become visible after an atomic save.
func (ks *keyStore) save(next map[string]keyRecord) error {
	if err := localstate.SaveJSON(ks.path, next); err != nil {
		return err
	}
	ks.keys, ks.dirty = next, false
	return nil
}

func (ks *keyStore) record(id string, row charge) {
	ks.mu.Lock()
	defer ks.mu.Unlock()
	k, ok := ks.keys[id]
	if !ok { // revoked while the turn was running
		return
	}
	k.LastUsed = &row.At
	k.Totals.add(row.usage)
	if k.ByModel == nil {
		k.ByModel = make(map[string]usage)
	}
	total := k.ByModel[row.Model]
	total.add(row.usage)
	k.ByModel[row.Model] = total
	k.Recent = append([]charge{row}, k.Recent[:min(len(k.Recent), maxRecent-1)]...)
	// A completed turn cannot be rolled back. Keep its charge in memory on
	// write failure and retry persistence before allowing another sub-key chat.
	ks.keys[id] = k
	if ks.save(ks.keys) != nil {
		ks.dirty = true
		log.Print("API key usage save failed; check state directory permissions and available space")
	}
}

func (ks *keyStore) list() []keySummary {
	ks.mu.Lock()
	defer ks.mu.Unlock()
	rows := make([]keySummary, 0, len(ks.keys))
	for _, k := range ks.keys {
		rows = append(rows, k.keySummary)
	}
	slices.SortFunc(rows, func(a, b keySummary) int {
		if a.CreatedAt == nil || b.CreatedAt == nil {
			return strings.Compare(a.ID, b.ID)
		}
		return b.CreatedAt.Compare(*a.CreatedAt)
	})
	return rows
}

func (ks *keyStore) details(id string) (object, bool) {
	ks.mu.Lock()
	defer ks.mu.Unlock()
	k, ok := ks.keys[id]
	return object{"usage": k.Totals, "byModel": maps.Clone(k.ByModel), "recent": k.Recent}, ok
}
