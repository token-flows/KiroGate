package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"time"

	"kiroacp/internal/acp"
)

const (
	sessionTTL  = time.Hour
	maxSessions = 1024
)

// The client still owns the full transcript. Keep only a digest of a completed
// branch and the opaque CLI handle. A routing hint alone never grants a load.
type sessionCache struct {
	mu      sync.Mutex
	entries map[[32]byte]sessionEntry
	path    string
}

type sessionEntry struct {
	acp.Session
	Hint        string `json:"hint,omitempty"`
	AccountHash string `json:"accountHash,omitempty"`
	memoryOnly  bool
}

// A CLI session is mutable. Consume its handle before starting the turn, so
// concurrent branches, cancellations and ambiguous failures never load it twice.
func (c *sessionCache) take(key [32]byte, now time.Time) acp.Session {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return acp.Session{}
	}
	delete(c.entries, key)
	if age := now.Sub(e.LastUsed); age < 0 || age >= sessionTTL {
		return acp.Session{}
	}
	// Never advance a handle that a restart could still find on disk. If
	// removal fails, the old snapshot is safe only because we replay in full.
	if !e.memoryOnly && !c.persist(now) {
		return acp.Session{}
	}
	return e.Session
}

func (c *sessionCache) put(key [32]byte, session acp.Session, now time.Time) {
	c.remember(key, sessionEntry{Session: session}, now)
}

func (c *sessionCache) remember(key [32]byte, entry sessionEntry, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[[32]byte]sessionEntry)
	}
	entry.LastUsed = now
	c.entries[key] = entry
	if len(c.entries) > maxSessions {
		oldest := key
		for k, e := range c.entries {
			if now.Sub(e.LastUsed) >= sessionTTL {
				delete(c.entries, k)
			} else if e.LastUsed.Before(c.entries[oldest].LastUsed) {
				oldest = k
			}
		}
		if len(c.entries) > maxSessions {
			delete(c.entries, oldest)
		}
	}
	if !entry.memoryOnly {
		c.persist(now) // Best effort: the turn has already completed.
	}
}

func (s *Server) chatSession(ctx context.Context, h http.Header, scope keyScope, account string, req *chatRequest, turn acp.Request, emit func(string) error) (acp.Result, error) {
	history := req.history
	if len(history) == 0 {
		return s.backend.Chat(ctx, turn, emit)
	}
	turn.KeepAlive = true
	// Unlike sticky routing, use the complete identity, configuration and
	// messages, without truncation. JSON framing separates arbitrary strings.
	prefix := sha256.New()
	enc := json.NewEncoder(prefix)
	if err := enc.Encode([]any{digestKey(s.key), scope.id, scope.generation, scope.adminTest, account,
		h.Get("X-Session-ID"), h.Get("X-Conversation-ID"), req.PromptCacheKey, req.User,
		turn.Model, turn.Effort, turn.Sampling, turn.Functions}); err != nil {
		return acp.Result{}, err
	}
	// Hash the last assistant reply separately so a streamed response never
	// has to be buffered to construct the next turn's key.
	branch := func(reply []byte) [32]byte {
		return sha256.Sum256(append(prefix.Sum(nil), reply...))
	}
	for i, m := range history {
		if i == len(history)-2 && m.Role == "assistant" && len(m.ToolCalls) == 0 {
			reply := sha256.Sum256([]byte(m.Content))
			now := time.Now()
			turn.Resume = s.sessions.take(branch(reply[:]), now)
			if turn.Resume.ID != "" {
				turn.ResumeAge = now.Sub(turn.Resume.LastUsed)
				turn.Delta = []acp.Block{acp.Text(history[len(history)-1].Content)}
			}
		}
		if err := enc.Encode(m); err != nil {
			return acp.Result{}, err
		}
	}
	answer := sha256.New()
	result, err := s.backend.Chat(ctx, turn, func(text string) error {
		_, _ = io.WriteString(answer, text)
		return emit(text)
	})
	if err == nil && ctx.Err() == nil && result.StopReason == "end_turn" && result.Call == nil && result.Session.ID != "" {
		// A local CLI login has no stable identity we can verify on restart.
		entry := sessionEntry{Session: result.Session, memoryOnly: account == "cli" || account == ""}
		if !entry.memoryOnly && scope.id != "" {
			entry.Hint = sessionHint(h, scope.id, req)
			entry.AccountHash = digestKey(account)
		}
		s.sessions.remember(branch(answer.Sum(nil)), entry, time.Now())
	}
	return result, err
}
