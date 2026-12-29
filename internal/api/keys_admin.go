package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"strings"
	"time"
)

func (s *Server) registerKeys(admin *Server) {
	for pattern, action := range map[string]string{
		"GET /admin/api-keys":               "list",
		"POST /admin/api-keys":              "create",
		"PUT /admin/api-keys/{id}":          "edit",
		"DELETE /admin/api-keys/{id}":       "delete",
		"POST /admin/api-keys/{id}/rotate":  "rotate",
		"GET /admin/api-keys/{id}/usage":    "usage",
		"DELETE /admin/api-keys/{id}/usage": "reset",
	} {
		s.HandleFunc(pattern, admin.protected(s.keys.handler(action)))
	}
	// Test the same binding, policy and billing as a bearer request, without
	// ever exposing the digest or needing the plaintext key in the browser.
	for pattern, next := range map[string]http.HandlerFunc{
		"GET /admin/api-keys/{id}/models":            s.models,
		"POST /admin/api-keys/{id}/chat/completions": s.chat,
	} {
		s.HandleFunc(pattern, s.protectedWithKey(admin.key, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			s.keys.serve(w, r, r.PathValue("id"), "", next)
		}))
	}
}

func (ks *keyStore) handler(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id := r.PathValue("id")
		switch action {
		case "list":
			writeJSON(w, 200, object{"keys": ks.list()})
			return
		case "usage":
			if data, ok := ks.details(id); ok {
				writeJSON(w, 200, data)
			} else {
				writeJSON(w, 404, apiError("invalid_request_error", "key_not_found", "API Key 不存在"))
			}
			return
		}
		var body []byte
		if action == "create" || action == "edit" {
			var err error
			body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<10))
			if err != nil || !json.Valid(body) || bytes.TrimSpace(body)[0] != '{' {
				writeJSON(w, 400, apiError("invalid_request_error", "invalid_key", "请提交不超过 32 KiB 的 JSON 对象"))
				return
			}
		}
		result, status, err := ks.change(action, id, body)
		if err != nil {
			if status == 500 {
				writeJSON(w, status, apiError("server_error", "key_save_failed", "无法保存密钥，请检查磁盘和目录权限"))
			} else {
				writeJSON(w, status, apiError("invalid_request_error", "invalid_key", err.Error()))
			}
			return
		}
		writeJSON(w, status, result)
	}
}

// Decode onto a copy, preserving omitted policy fields on partial updates.
// Explicit null clears an expiry, budget or binding; usage is never writable.
func (ks *keyStore) edit(k *keyRecord, body []byte) error {
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil || len(fields) == 0 {
		return errors.New("请填写密钥设置")
	}
	for name, raw := range fields {
		switch name {
		case "name", "enabled", "limitUnit":
			if string(raw) == "null" {
				return errors.New("名称、状态和额度单位不能为空")
			}
		case "expiresAt", "spendingLimit", "boundCredentialIds":
		default:
			return errors.New("包含不允许修改的字段")
		}
	}
	// Unmarshalling into existing pointers or slices would mutate the live
	// policy even if validation or the subsequent disk write fails.
	p := k.keyPolicy
	if fields["expiresAt"] != nil {
		p.ExpiresAt = nil
	}
	if fields["spendingLimit"] != nil {
		p.SpendingLimit = nil
	}
	if fields["boundCredentialIds"] != nil {
		p.BoundCredentialIDs = nil
	}
	if json.Unmarshal(body, &p) != nil || !p.valid() {
		return errors.New("名称须为 1–80 个字符；限额须为正数，单位为 credits 或 usd；到期时间须为 ISO 日期")
	}
	p.Name = strings.TrimSpace(p.Name)
	for id, other := range ks.keys {
		if id != k.ID && strings.EqualFold(other.Name, p.Name) {
			return errors.New("密钥名称已存在")
		}
	}
	if fields["boundCredentialIds"] != nil {
		_, list := ks.accounts.List()
		allowed := map[string]bool{"cli": true}
		for _, row := range list {
			allowed[row.ID] = true
		}
		for _, id := range p.BoundCredentialIDs {
			if !allowed[id] {
				return errors.New("绑定账号不存在或重复，请重新选择")
			}
			delete(allowed, id)
		}
	}
	k.keyPolicy = p
	return nil
}

func (ks *keyStore) change(action, id string, body []byte) (object, int, error) {
	ks.mu.Lock()
	defer ks.mu.Unlock()
	k, exists := ks.keys[id]
	if action != "create" && !exists {
		return nil, 404, errors.New("API Key 不存在")
	}
	if id == primaryID && action != "reset" {
		return nil, 403, errors.New("主密钥只能通过环境变量修改")
	}
	next := maps.Clone(ks.keys)
	response := object{"success": true}
	status := 200
	switch action {
	case "delete":
		delete(next, id)
	case "reset":
		if ks.pending[id] > 0 {
			return nil, 409, errors.New("仍有请求在结算，请稍后重置")
		}
		k.Totals, k.ByModel, k.Recent, k.LastUsed = usage{}, nil, nil, nil
	case "create", "edit", "rotate":
		if action == "create" {
			now := time.Now().UTC()
			k.CreatedAt, k.Enabled, k.LimitUnit = &now, true, "credits"
			status = 201
		}
		if action != "rotate" {
			if err := ks.edit(&k, body); err != nil {
				return nil, 400, err
			}
		}
		if action != "edit" {
			secret, err := issueSecret(&k)
			if err != nil || (action == "create" && ks.keys[k.ID].ID != "") {
				return nil, 500, errors.New("key generation failed")
			}
			response["key"] = secret
		}
	}
	if action != "delete" {
		next[k.ID] = k
		response["item"] = k.keySummary
	}
	if err := ks.save(next); err != nil {
		return nil, 500, err
	}
	return response, status, nil
}
