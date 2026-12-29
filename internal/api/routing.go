package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"slices"
	"strings"

	"kiroacp/internal/accounts"
	"kiroacp/internal/acp"
)

// Derive a stable routing hint, not a stored conversation. Never retain a
// client header or message body in the sticky cache. Scope it to the API key.
func sessionHint(h http.Header, keyID string, req *chatRequest) string {
	hash := sha256.New()
	field := func(value string) {
		hash.Write([]byte(value[:min(len(value), 4096)]))
		hash.Write([]byte{0})
	}
	field(keyID)
	for _, value := range []string{h.Get("X-Session-ID"), h.Get("X-Conversation-ID"), req.PromptCacheKey, req.User} {
		if value = strings.TrimSpace(value); value != "" {
			field("explicit")
			field(value)
			return hex.EncodeToString(hash.Sum(nil))
		}
	}
	field("fallback")
	for _, msg := range req.Messages {
		if msg.Role == "system" || msg.Role == "developer" || msg.Role == "user" {
			field(msg.Role)
			field(string(msg.Content[:min(len(msg.Content), 4096)]))
		}
		if msg.Role == "user" {
			break
		}
	}
	names := make([]string, 0, len(req.Tools))
	for _, tool := range req.Tools {
		names = append(names, tool.Function.Name)
	}
	slices.Sort(names)
	for _, name := range names {
		field(name)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func classifyAttempt(err error) (accounts.Outcome, bool) {
	switch {
	case err == nil, errors.Is(err, errStop):
		return accounts.Success, false
	case errors.Is(err, accounts.ErrRevoked):
		return accounts.Revoked, true
	case errors.Is(err, accounts.ErrSave), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return accounts.Neutral, false
	case errors.Is(err, acp.ErrRateLimit):
		return accounts.Throttled, true
	case errors.Is(err, acp.ErrQuota):
		return accounts.Quota, true
	case errors.Is(err, acp.ErrAuth):
		return accounts.AuthFailure, true
	case errors.Is(err, acp.ErrModel):
		return accounts.Neutral, true
	default:
		// Unknown ACP errors may follow execution. Never replay them blindly.
		return accounts.Neutral, false
	}
}

// One global slot, deadline and key budget cover all attempts. Never retry
// on the same account, after emission (including buffered output), or if
// Kiro already reported a charge. Only the final turn reaches key billing.
func (s *Server) dispatch(ctx context.Context, r accounts.Route, attempt func(context.Context, string) (acp.Result, error, bool)) (acp.Result, string, error) {
	if s.keys == nil {
		result, err, _ := attempt(ctx, "cli")
		return result, "cli", err
	}
	store := s.keys.accounts
	var last error
	for len(r.Tried) < 9 {
		pinned, id, err := store.Acquire(ctx, r)
		if err != nil {
			if last != nil && ctx.Err() == nil {
				return acp.Result{}, "", last
			}
			return acp.Result{}, "", err
		}
		result, err, emitted := attempt(pinned, id)
		outcome, retry := classifyAttempt(err)
		store.Finish(r, id, outcome, result.Credits)
		if !retry || emitted || result.Call != nil || result.Credits != nil || ctx.Err() != nil {
			return result, id, err
		}
		last = err
		r.Tried = append(r.Tried, id)
	}
	return acp.Result{}, "", last
}

func (s *Server) routedModels(ctx context.Context) ([]string, error) {
	scope, _ := ctx.Value(billingKey{}).(keyScope)
	var ids []string
	_, _, err := s.dispatch(ctx, accounts.Route{Allowed: scope.allowed}, func(pinned context.Context, _ string) (acp.Result, error, bool) {
		var err error
		ids, err = s.backend.Models(pinned)
		return acp.Result{}, err, false
	})
	return ids, err
}

func (s *Server) routedChat(w http.ResponseWriter, r *http.Request, req *chatRequest, turn acp.Request, emit func(string) error) (acp.Result, string, error) {
	scope, _ := r.Context().Value(billingKey{}).(keyScope)
	route := accounts.Route{Allowed: scope.allowed, Model: turn.Model}
	if scope.id != "" {
		route.Session = sessionHint(r.Header, scope.id, req)
	}
	return s.dispatch(r.Context(), route, func(ctx context.Context, id string) (acp.Result, error, bool) {
		if scope.adminTest {
			w.Header().Set("X-Kiro-Account-ID", id)
		}
		w.Header().Del("X-Kiro-Ignored-Parameters")
		w.Header().Del("X-Kiro-Session")
		turn.OnSession = func(reused bool) {
			status := "new"
			if reused {
				status = "reused"
			}
			w.Header().Set("X-Kiro-Session", status)
		}
		emitted := false
		result, err := s.chatSession(ctx, r.Header, scope, id, req, turn, func(text string) error {
			emitted = emitted || text != ""
			return emit(text)
		})
		return result, err, emitted
	})
}
