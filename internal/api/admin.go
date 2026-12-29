package api

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"time"

	"kiroacp/internal/accounts"
)

//go:embed admin.html
var adminHTML []byte

//go:embed admin.js
var adminJS []byte

//go:embed playground.js
var playgroundJS []byte

//go:embed keys.js
var keysJS []byte

func accountQuery[T any](query func(context.Context, string) (T, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		result, err := query(r.Context(), r.PathValue("id"))
		switch {
		case err == nil:
			writeJSON(w, 200, result)
		case errors.Is(err, accounts.ErrNotFound):
			writeJSON(w, 404, apiError("invalid_request_error", "account_not_found", err.Error()))
		case errors.Is(err, accounts.ErrSave):
			writeJSON(w, 500, apiError("server_error", "save_failed", err.Error()))
		default:
			writeJSON(w, 502, apiError("server_error", "account_query_failed", err.Error()))
		}
	}
}

// RegisterAdmin is opt-in. Neither a proxy bearer key nor a public page load
// grants access to account metadata or permits changing the service identity.
func RegisterAdmin(mux *Server, key string, store *accounts.Store, limitPath string) error {
	if key == "" {
		return nil
	}
	// Management remains available even when every proxy slot is occupied.
	admin := &Server{ServeMux: mux.ServeMux, key: key, timeout: 5 * time.Minute, limit: 3}
	settings, err := mux.concurrencyHandler(limitPath)
	if err != nil {
		return err
	}
	mux.keys, err = openKeys(filepath.Join(filepath.Dir(limitPath), "api-keys.json"), store)
	if err != nil {
		return err
	}
	reporting, err := mux.reportingHandler(filepath.Join(filepath.Dir(limitPath), "usage-reporting.json"))
	if err != nil {
		return err
	}
	mux.registerKeys(admin)
	for _, method := range []string{"GET", "PUT", "DELETE"} {
		mux.HandleFunc(method+" /admin/config/usage-reporting", admin.protected(reporting))
		mux.HandleFunc(method+" /admin/concurrency", admin.protected(settings))
	}
	page := func(kind string, body []byte) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", kind+"; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'unsafe-inline'; img-src data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
			w.Write(body)
		}
	}
	mux.HandleFunc("GET /admin", page("text/html", adminHTML))
	mux.HandleFunc("GET /admin.js", page("text/javascript", adminJS))
	mux.HandleFunc("GET /admin/playground.js", page("text/javascript", playgroundJS))
	mux.HandleFunc("GET /admin/keys.js", page("text/javascript", keysJS))
	playground := func(next http.HandlerFunc) http.HandlerFunc {
		return mux.protectedWithKey(key, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			id := r.PathValue("id")
			if id != "cli" && !store.Has(id) {
				writeJSON(w, 404, apiError("invalid_request_error", "account_not_found", accounts.ErrNotFound.Error()))
				return
			}
			// Explicit account tests use a singleton pool and never escape it.
			ctx := context.WithValue(r.Context(), billingKey{}, keyScope{generation: digestKey(key), allowed: []string{id}, adminTest: true})
			next(w, r.WithContext(ctx))
		})
	}
	mux.HandleFunc("GET /admin/playground/{id}/models", playground(mux.models))
	mux.HandleFunc("POST /admin/playground/{id}/chat/completions", playground(mux.chat))
	list := func(w http.ResponseWriter, r *http.Request) {
		mode, active, rows := store.Snapshot()
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, 200, object{"active": active, "accounts": rows, "mode": mode})
	}
	mux.HandleFunc("GET /admin/accounts", admin.protected(list))
	mux.HandleFunc("GET /admin/config/load-balancing", admin.protected(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, 200, object{"mode": store.Mode()})
	}))
	configure := func(apply func(string, []byte) error) http.HandlerFunc {
		return admin.protected(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
			if err == nil {
				err = apply(r.PathValue("id"), data)
			}
			switch {
			case err == nil:
				list(w, r)
			case errors.Is(err, accounts.ErrNotFound):
				writeJSON(w, 404, apiError("invalid_request_error", "account_not_found", err.Error()))
			case errors.Is(err, accounts.ErrSave):
				writeJSON(w, 500, apiError("server_error", "save_failed", err.Error()))
			default:
				writeJSON(w, 400, apiError("invalid_request_error", "invalid_policy", "请检查账号策略、优先级、RPM 和保留额度"))
			}
		})
	}
	mux.HandleFunc("PUT /admin/config/load-balancing", configure(func(_ string, data []byte) error {
		var setting struct{ Mode string }
		if json.Unmarshal(data, &setting) != nil {
			return accounts.ErrPolicy
		}
		return store.SetMode(setting.Mode)
	}))
	mux.HandleFunc("PUT /admin/accounts/{id}/policy", configure(store.UpdatePolicy))
	mux.HandleFunc("GET /admin/accounts/{id}/balance", admin.protected(accountQuery(store.Balance)))
	mux.HandleFunc("GET /admin/accounts/{id}/models", admin.protected(accountQuery(store.Models)))
	mux.HandleFunc("POST /admin/accounts/import", admin.protected(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2<<20))
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, 413, apiError("invalid_request_error", "request_too_large", "JSON 文件不能超过 2 MiB"))
			return
		}
		if err != nil {
			writeJSON(w, 400, apiError("invalid_request_error", "read_failed", "无法读取 JSON 文件"))
			return
		}
		rows, err := store.Import(r.Context(), body)
		if r.Context().Err() != nil {
			writeJSON(w, 504, apiError("server_error", "timeout", "导入中断，请刷新账号列表确认已保存的账号"))
			return
		}
		if err != nil {
			writeJSON(w, 400, apiError("invalid_request_error", "invalid_import", err.Error()))
			return
		}
		writeJSON(w, 200, object{"results": rows})
	}))
	change := func(action func(string) error) http.HandlerFunc {
		return admin.protected(func(w http.ResponseWriter, r *http.Request) {
			id := r.PathValue("id")
			if id == "cli" {
				id = ""
			}
			if err := action(id); err != nil {
				if errors.Is(err, accounts.ErrNotFound) {
					writeJSON(w, 404, apiError("invalid_request_error", "account_not_found", err.Error()))
				} else if errors.Is(err, accounts.ErrDisabled) {
					writeJSON(w, 409, apiError("invalid_request_error", "account_disabled", err.Error()))
				} else {
					writeJSON(w, 500, apiError("server_error", "save_failed", "无法保存账号配置"))
				}
				return
			}
			list(w, r)
		})
	}
	mux.HandleFunc("POST /admin/accounts/{id}/activate", change(store.Activate))
	mux.HandleFunc("DELETE /admin/accounts/{id}", change(store.Delete))
	return nil
}
