package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"

	"kiroacp/internal/localstate"
)

// Each admitted request may spawn a CLI process. Bound admin overrides without
// changing the existing MAX_CONCURRENCY contract for operators.
const maxAdminConcurrency = 128

type concurrencySetting struct {
	Limit int `json:"maxConcurrency"`
}

func (c concurrencySetting) valid() bool {
	return c.Limit >= 1 && c.Limit <= maxAdminConcurrency
}

// Register before serving requests. The environment remains the fallback, not
// a second setting for the UI to overwrite.
func (s *Server) concurrencyHandler(path string) (http.HandlerFunc, error) {
	fallback := s.limit
	overridden := false
	data, err := os.ReadFile(path)
	if err == nil {
		var saved concurrencySetting
		if json.Unmarshal(data, &saved) != nil || !saved.valid() {
			return nil, fmt.Errorf("invalid maxConcurrency in %s (expected 1–%d)", path, maxAdminConcurrency)
		}
		s.limit, overridden = saved.Limit, true
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	// Serialize admin writes through their publication to the live limiter.
	// Normal proxy requests never wait for filesystem I/O.
	var settingsMu sync.Mutex
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var update concurrencySetting
		if r.Method == http.MethodPut {
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1024))
			if err != nil || json.Unmarshal(body, &update) != nil || !update.valid() {
				msg := fmt.Sprintf("并发上限必须是 1 至 %d 的整数。", maxAdminConcurrency)
				writeJSON(w, 400, apiError("invalid_request_error", "invalid_concurrency", msg))
				return
			}
		}
		settingsMu.Lock()
		defer settingsMu.Unlock()
		if r.Method == http.MethodPut || r.Method == http.MethodDelete {
			var err error
			if r.Method == http.MethodPut {
				err = localstate.SaveJSON(path, update)
			} else {
				update.Limit = fallback
				err = os.Remove(path)
				if errors.Is(err, os.ErrNotExist) {
					err = nil
				}
			}
			if err != nil {
				writeJSON(w, 500, apiError("server_error", "save_failed", "并发设置保存失败，原上限仍然有效。请检查目录权限。"))
				return
			}
			s.mu.Lock()
			s.limit = update.Limit
			s.mu.Unlock()
			overridden = r.Method == http.MethodPut
		}
		writeJSON(w, 200, object{"maxConcurrency": s.MaxConcurrency(), "defaultConcurrency": fallback, "overridden": overridden, "maximum": maxAdminConcurrency})
	}, nil
}
