package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"sync"

	"kiroacp/internal/localstate"
)

// An explicit false must override an enabled environment default. Never
// activate a billing-affecting setting unless the admin write succeeded.
func (s *Server) reportingHandler(path string) (http.HandlerFunc, error) {
	fallback := s.ReportEstimates.Load()
	data, err := os.ReadFile(path)
	overridden := err == nil
	if overridden {
		var saved *bool
		if json.Unmarshal(data, &saved) != nil || saved == nil {
			return nil, errors.New("invalid usage reporting override")
		}
		s.ReportEstimates.Store(*saved)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var mu sync.Mutex
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var update struct {
			Enabled *bool `json:"enabled"`
		}
		if r.Method == http.MethodPut {
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1024))
			if err != nil || json.Unmarshal(body, &update) != nil || update.Enabled == nil {
				writeJSON(w, 400, apiError("invalid_request_error", "invalid_reporting", "enabled 必须为布尔值。"))
				return
			}
		}
		mu.Lock()
		defer mu.Unlock()
		if r.Method != http.MethodGet {
			next := fallback
			var err error
			if update.Enabled != nil {
				next = *update.Enabled
				err = localstate.SaveJSON(path, next)
			} else {
				err = os.Remove(path)
				if errors.Is(err, os.ErrNotExist) {
					err = nil
				}
			}
			if err != nil {
				writeJSON(w, 500, apiError("server_error", "save_failed", "用量上报设置未保存，原设置仍然生效。"))
				return
			}
			s.ReportEstimates.Store(next)
			overridden = update.Enabled != nil
		}
		writeJSON(w, 200, object{"enabled": s.ReportEstimates.Load(), "overridden": overridden, "defaultEnabled": fallback})
	}, nil
}
