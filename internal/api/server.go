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
	"time"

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
	backend Backend
	key     string
	timeout time.Duration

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
	mux.HandleFunc("GET /v1/models", s.protected(s.models))
	mux.HandleFunc("POST /v1/chat/completions", s.protected(s.chat))
	return s
}

func (s *Server) protected(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") || s.key == "" || subtle.ConstantTimeCompare([]byte(token), []byte(s.key)) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeJSON(w, 401, apiError("authentication_error", "invalid_api_key", "Missing or invalid proxy API key."))
			return
		}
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
	ids, err := s.backend.Models(r.Context())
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

func (s *Server) chat(w http.ResponseWriter, r *http.Request) {
	var body []byte
	var err error
	if r.ContentLength <= maxRequestBytes {
		body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	}
	var tooLarge *http.MaxBytesError
	if r.ContentLength > maxRequestBytes || errors.As(err, &tooLarge) {
		writeJSON(w, 413, apiError("invalid_request_error", "request_too_large", "Maximum request size is 24 MiB."))
		return
	}
	var req chatRequest
	if err != nil || json.Unmarshal(body, &req) != nil {
		writeJSON(w, 400, apiError("invalid_request_error", "invalid_json", "Invalid chat completion request JSON."))
		return
	}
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
	turn.OnIgnored = func(names []string) { w.Header().Set("X-Kiro-Ignored-Parameters", strings.Join(names, ", ")) }
	c := newCompletion(w, req, stops)
	result, err := s.backend.Chat(r.Context(), turn, c.emit)
	if errors.Is(err, errStop) {
		result.StopReason = "end_turn"
	} else if err != nil {
		backendError(r.Context(), w, c, err)
		return
	}
	switch result.StopReason {
	case "end_turn":
		c.finish("stop", result)
	case "max_tokens", "max_turn_requests":
		c.finish("length", result)
	case "refusal":
		c.finish("content_filter", result)
	case "tool_calls":
		c.finish("tool_calls", result)
	default:
		backendError(r.Context(), w, c, errors.New("unexpected ACP stop reason"))
	}
}

func backendError(ctx context.Context, w http.ResponseWriter, c *completion, err error) {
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
	case errors.Is(err, acp.ErrAuth):
		status, body = 503, apiError("server_error", "kiro_auth_required", "Check the active imported account or run kiro-cli login for the proxy service account.")
	case errors.Is(err, acp.ErrRateLimit):
		status, body = 429, apiError("rate_limit_error", "kiro_rate_limit", "Kiro rate limit reached.")
	default:
		log.Printf("ACP request failed: %v", err)
	}
	if c != nil && c.started {
		if c.event(body) == nil {
			io.WriteString(w, "data: [DONE]\n\n")
		}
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
