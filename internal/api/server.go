package api

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"kiroacp/internal/accounts"
	"kiroacp/internal/acp"
)

//go:embed openapi.yaml
var spec []byte

type object = map[string]any

type Backend interface {
	Models(context.Context) ([]string, error)
	Chat(ctx context.Context, req acp.Request, emit func(string) error) (acp.Result, error)
}

type Server struct {
	*http.ServeMux
	backend  Backend
	sessions sessionCache
	// ReportEstimates opts downstream consumers into estimated OpenAI usage.
	// Admin overrides are snapshotted once per request.
	ReportEstimates atomic.Bool
	keys            *keyStore
	key             string
	timeout         time.Duration

	mu       sync.Mutex
	limit    int
	inFlight int
}

// Count running requests instead of replacing a semaphore when the limit
// changes. Existing requests keep their slots until their handlers return.
func (s *Server) acquire() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inFlight >= s.limit {
		return false
	}
	s.inFlight++
	return true
}

func (s *Server) release() {
	s.mu.Lock()
	s.inFlight--
	s.mu.Unlock()
}

func (s *Server) MaxConcurrency() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.limit
}

func New(backend Backend, key string, timeout time.Duration, concurrency int) *Server {
	mux := http.NewServeMux()
	s := &Server{ServeMux: mux, backend: backend, key: key, timeout: timeout, limit: concurrency}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, object{"status": "ok"})
	})
	mux.HandleFunc("GET /openapi.yaml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		w.Write(spec)
	})
	mux.HandleFunc("GET /v1/models", s.proxyEndpoint(s.models))
	mux.HandleFunc("POST /v1/chat/completions", s.proxyEndpoint(s.chat))
	mux.HandleFunc("POST /v1/responses", s.proxyEndpoint(s.responses))
	return s
}

func unauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	writeJSON(w, 401, apiError("authentication_error", "invalid_api_key", "Missing or invalid API key."))
}

func bearer(r *http.Request) string {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return token
}

func (s *Server) proxyEndpoint(next http.HandlerFunc) http.HandlerFunc {
	limited := s.limited(next)
	return func(w http.ResponseWriter, r *http.Request) {
		token := bearer(r)
		if s.key == "" || token == "" {
			unauthorized(w)
			return
		}
		id, secret := primaryID, ""
		if subtle.ConstantTimeCompare([]byte(token), []byte(s.key)) != 1 {
			if s.keys == nil || !strings.HasPrefix(token, keyPrefix) {
				unauthorized(w)
				return
			}
			id, _, _ = strings.Cut(strings.TrimPrefix(token, keyPrefix), ".")
			secret = token
		}
		if s.keys == nil {
			limited(w, r)
			return
		}
		s.keys.serve(w, r, id, secret, limited)
	}
}

func (s *Server) protected(next http.HandlerFunc) http.HandlerFunc {
	return s.protectedWithKey(s.key, next)
}

// The playground authenticates as admin but runs under the same live limit
// and timeout as /v1. It must not consume the slots reserved for management.
func (s *Server) protectedWithKey(key string, next http.HandlerFunc) http.HandlerFunc {
	limited := s.limited(next)
	return func(w http.ResponseWriter, r *http.Request) {
		if key == "" || subtle.ConstantTimeCompare([]byte(bearer(r)), []byte(key)) != 1 {
			unauthorized(w)
			return
		}
		limited(w, r)
	}
}

func (s *Server) limited(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.acquire() {
			w.Header().Set("Retry-After", "1")
			writeJSON(w, 429, apiError("rate_limit_error", "server_busy", "Too many concurrent Kiro requests."))
			return
		}
		defer s.release()
		ctx, cancel := context.WithTimeout(r.Context(), s.timeout)
		defer cancel()
		deadline, _ := ctx.Deadline()
		_ = http.NewResponseController(w).SetWriteDeadline(deadline.Add(5 * time.Second))
		next(w, r.WithContext(ctx))
	}
}

func (s *Server) models(w http.ResponseWriter, r *http.Request) {
	ids, err := s.routedModels(r.Context())
	if err != nil {
		backendError(r.Context(), w, nil, err)
		return
	}
	models := make([]object, 0, len(ids))
	for _, id := range ids {
		models = append(models, object{"id": id, "object": "model", "created": 0, "owned_by": "kiro"})
	}
	writeJSON(w, 200, object{"object": "list", "data": models})
}

func readChatBody(w http.ResponseWriter, r *http.Request) []byte {
	var body []byte
	var err error
	if r.ContentLength <= maxRequestBytes {
		body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	}
	var tooLarge *http.MaxBytesError
	if r.ContentLength > maxRequestBytes || errors.As(err, &tooLarge) {
		writeJSON(w, 413, apiError("invalid_request_error", "request_too_large", "Maximum request size is 24 MiB."))
		return nil
	}
	if err != nil || len(body) == 0 {
		writeJSON(w, 400, apiError("invalid_request_error", "invalid_json", "Invalid request body."))
		return nil
	}
	return body
}

func (s *Server) chat(w http.ResponseWriter, r *http.Request) {
	body := readChatBody(w, r)
	if body == nil {
		return
	}
	var req chatRequest
	if json.Unmarshal(body, &req) != nil {
		writeJSON(w, 400, apiError("invalid_request_error", "invalid_json", "Invalid chat completion request JSON."))
		return
	}
	s.runChat(w, r, req, nil)
}

// Both endpoints enter this path after a single admission. No internal HTTP
// forwarding: routing, session ownership, cancellation and charges stay shared.
func (s *Server) runChat(w http.ResponseWriter, r *http.Request, req chatRequest, responses *responsesRequest) {
	stops, err := req.stops()
	if err != nil {
		writeJSON(w, 400, apiError("invalid_request_error", "invalid_stop", err.Error()))
		return
	}
	turn, err := req.prompt(r.Context())
	if err != nil {
		switch {
		case r.Context().Err() != nil:
			backendError(r.Context(), w, nil, err)
		case errors.Is(err, errImageSize):
			writeJSON(w, 413, apiError("invalid_request_error", "image_too_large", err.Error()))
		default:
			writeJSON(w, 400, apiError("invalid_request_error", "invalid_request", err.Error()))
		}
		return
	}
	turn.OnIgnored = func(names []string) {
		ignored := strings.Join(names, ", ")
		if responses != nil {
			ignored = strings.ReplaceAll(ignored, "max_completion_tokens", "max_output_tokens")
		}
		w.Header().Set("X-Kiro-Ignored-Parameters", ignored)
	}
	base := newCompletion(w, req, stops)
	var c turnWriter = base
	if responses != nil {
		c = newResponseWriter(base, responses)
	}
	scope, _ := r.Context().Value(billingKey{}).(keyScope)
	keyID := scope.id
	var output tokenCounter
	emit := c.emit
	report := (scope.adminTest || s.ReportEstimates.Load()) && (!req.Stream || req.StreamOptions.IncludeUsage)
	if keyID != "" || report {
		emit = func(text string) error {
			output.append(text)
			return c.emit(text)
		}
	}
	result, accountID, err := s.routedChat(w, r, &req, turn, emit)
	if errors.Is(err, errStop) {
		result.StopReason = "end_turn"
	} else if err != nil {
		backendError(r.Context(), w, c, err)
		return
	}
	var reason string
	switch result.StopReason {
	case "end_turn":
		reason = "stop"
	case "max_tokens", "max_turn_requests":
		reason = "length"
	case "refusal":
		reason = "content_filter"
	case "tool_calls":
		reason = "tool_calls"
	default:
		backendError(r.Context(), w, c, errors.New("unexpected ACP stop reason"))
		return
	}
	// Settle once regardless of stream_options. Generate the wire usage from
	// this very same snapshot; reporting estimates never changes local charges.
	if keyID != "" || report {
		model := result.Model
		if model == "" {
			model = turn.Model
		}
		meter := result
		if errors.Is(err, errStop) {
			meter.StopReason = "interrupted"
		}
		u := bill(model, &req, turn.Functions, output, meter)
		row := charge{usage: u, Model: model, AccountID: accountID, At: time.Now().UTC(), Stream: req.Stream,
			SessionTurn: result.Session.Turn, CacheSource: u.cacheMethod}
		if result.Session.ID != "" {
			row.SessionRef = digestKey(result.Session.ID)[:12]
		}
		if keyID != "" {
			s.keys.record(keyID, row)
		}
		if report {
			c.report(&result, row, scope.adminTest)
		}
	}
	c.finish(reason, result)
}

func backendError(ctx context.Context, w http.ResponseWriter, c turnWriter, err error) {
	status := http.StatusBadGateway
	body := apiError("server_error", "kiro_error", "Kiro ACP request failed. Check CLI version, login and proxy logs.")
	switch {
	case ctx.Err() == context.Canceled:
		return
	case ctx.Err() == context.DeadlineExceeded || errors.Is(err, context.DeadlineExceeded):
		status, body = 504, apiError("server_error", "kiro_timeout", "Kiro ACP request timed out.")
	case errors.Is(err, acp.ErrImages), errors.Is(err, acp.ErrTools), errors.Is(err, acp.ErrEffort):
		status, body = 400, apiError("invalid_request_error", "unsupported_capability", err.Error())
	case errors.Is(err, acp.ErrToolRequired):
		status, body = 502, apiError("server_error", "tool_choice_not_satisfied", err.Error())
	case errors.Is(err, acp.ErrModel):
		status, body = 404, apiError("invalid_request_error", "model_not_found", "Model unavailable. See GET /v1/models.")
	case errors.Is(err, accounts.ErrUnavailable):
		status, body = 403, apiError("permission_error", "key_unbound", "No bound account is available.")
	case errors.Is(err, accounts.ErrBusy):
		status, body = 429, apiError("rate_limit_error", "accounts_busy", "All eligible accounts are busy.")
	case errors.Is(err, accounts.ErrDisabled):
		status, body = 503, apiError("server_error", "accounts_disabled", "No enabled account is available.")
	case errors.Is(err, accounts.ErrDepleted), errors.Is(err, acp.ErrQuota):
		status, body = 402, apiError("insufficient_quota", "accounts_depleted", "Account quota exhausted or reserved.")
	case errors.Is(err, acp.ErrAuth):
		status, body = 503, apiError("server_error", "kiro_auth_required", "Check the active imported account or run kiro-cli login for the proxy service account.")
	case errors.Is(err, acp.ErrRateLimit):
		status, body = 429, apiError("rate_limit_error", "kiro_rate_limit", "Kiro rate limit reached.")
	default:
		log.Printf("ACP request failed: %v", err)
	}
	if c != nil && c.streamError(body) {
		return
	}
	writeJSON(w, status, body)
}

func apiError(kind, code, message string) object {
	return object{"error": object{"type": kind, "code": code, "message": message, "param": nil}}
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}
