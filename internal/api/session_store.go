package api

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"os"
	"time"

	"kiroacp/internal/localstate"
)

// Only the branch digest and the CLI continuation handle belong on disk.
// LastUsed is the completion time, not the time of the latest snapshot.
type storedSession struct {
	Branch string `json:"branch"`
	sessionEntry
}

// EnableSessionStore restores a private, single-server cache before serving.
// A bad snapshot is never partially installed or overwritten on startup.
func (s *Server) EnableSessionStore(path string) error {
	if path == "" {
		return errors.New("empty session store path")
	}
	c := &s.sessions
	c.mu.Lock()
	defer c.mu.Unlock()
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.New("cannot read session store")
	}
	var records []storedSession
	if err == nil && (json.Unmarshal(data, &records) != nil || records == nil || len(records) > maxSessions) {
		return errors.New("invalid session store")
	}
	now := time.Now()
	entries := make(map[[32]byte]sessionEntry, len(records))
	seen := make(map[string]bool, len(records))
	for _, r := range records {
		var key [32]byte
		if len(r.Branch) != hex.EncodedLen(len(key)) || r.ID == "" || r.Turn < 1 || r.LastUsed.IsZero() {
			return errors.New("invalid session store record")
		}
		if _, err := hex.Decode(key[:], []byte(r.Branch)); err != nil {
			return errors.New("invalid session store branch")
		}
		if age := now.Sub(r.LastUsed); age >= 0 && age < sessionTTL {
			if _, exists := entries[key]; exists || seen[r.ID] {
				return errors.New("duplicate session store branch or handle")
			}
			seen[r.ID] = true
			entries[key] = r.sessionEntry
		}
	}
	// Rebuild the sticky hint as well, so round-robin selection after restart
	// can find the original account. It is never an authorization decision.
	if s.keys != nil {
		_, rows := s.keys.accounts.List()
		ids := make(map[string]string, len(rows))
		for _, row := range rows {
			ids[digestKey(row.ID)] = row.ID
		}
		for _, e := range entries {
			if id := ids[e.AccountHash]; id != "" && len(e.Hint) == 64 {
				s.keys.accounts.RestoreAffinity(e.Hint, id, e.LastUsed)
			}
		}
	}
	c.entries, c.path = entries, path
	return nil
}

// Called with c.mu held so an older snapshot can never undo a consumption.
func (c *sessionCache) persist(now time.Time) bool {
	if c.path == "" {
		return true
	}
	records := make([]storedSession, 0, len(c.entries))
	for key, e := range c.entries {
		if !e.memoryOnly && now.Sub(e.LastUsed) < sessionTTL {
			records = append(records, storedSession{Branch: hex.EncodeToString(key[:]), sessionEntry: e})
		}
	}
	if err := localstate.SaveJSON(c.path, records); err != nil {
		log.Print("session store save failed; check state directory permissions and available space")
		return false
	}
	return true
}
