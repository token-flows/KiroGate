package api

import (
	"context"
	_ "embed"
	"errors"
	"io"
	"net/http"
	"time"

	"kiroacp/internal/accounts"
)

//go:embed admin.html
var adminHTML []byte

//go:embed admin.js
var adminJS []byte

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
	for _, method := range []string{"GET", "PUT", "DELETE"} {
		mux.HandleFunc(method+" /admin/concurrency", admin.protected(settings))
	}
	page := func(kind string, body []byte) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", kind+"; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
			w.Write(body)
		}
	}
	mux.HandleFunc("GET /admin", page("text/html", adminHTML))
	mux.HandleFunc("GET /admin.js", page("text/javascript", adminJS))
	list := func(w http.ResponseWriter, r *http.Request) {
		active, rows := store.List()
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, 200, object{"active": active, "accounts": rows})
	}
	mux.HandleFunc("GET /admin/accounts", admin.protected(list))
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
