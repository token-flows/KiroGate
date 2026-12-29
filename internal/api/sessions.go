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
}

type sessionEntry struct {
	session acp.Session
	expires time.Time
}

// A CLI session is mutable. Consume its handle before starting the turn, so
// concurrent branches, cancellations and ambiguous failures never load it twice.
func (c *sessionCache) take(key [32]byte, now time.Time) acp.Session {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[key]
	delete(c.entries, key)
	if now.Before(e.expires) {
		return e.session
	}
	return acp.Session{}
}

func (c *sessionCache) put(key [32]byte, session acp.Session, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[[32]byte]sessionEntry)
	}
	c.entries[key] = sessionEntry{session, now.Add(sessionTTL)}
	if len(c.entries) > maxSessions {
		oldest := key
		for k, e := range c.entries {
			if !now.Before(e.expires) {
				delete(c.entries, k)
			} else if e.expires.Before(c.entries[oldest].expires) {
				oldest = k
			}
		}
		if len(c.entries) > maxSessions {
			delete(c.entries, oldest)
		}
	}
}

func (s *Server) chatSession(ctx context.Context, h http.Header, scope keyScope, account string, req *chatRequest, turn acp.Request, emit func(string) error) (acp.Result, error) {
	history := req.history
	if len(history) == 0 {
		return s.backend.Chat(ctx, turn, emit)
	}
	// Unlike sticky routing, use the complete identity, configuration and
	// messages, without truncation. JSON framing separates arbitrary strings.
	prefix := sha256.New()
	enc := json.NewEncoder(prefix)
	if err := enc.Encode([]any{scope.id, scope.generation, scope.adminTest, account,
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
			turn.Resume = s.sessions.take(branch(reply[:]), time.Now())
			if turn.Resume.ID != "" {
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
		s.sessions.put(branch(answer.Sum(nil)), result.Session, time.Now())
	}
	return result, err
}
