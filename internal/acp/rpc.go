package acp

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"

	"kiroacp/internal/accounts"
)

var (
	ErrAuth            = errors.New("Kiro CLI authentication required")
	ErrModel           = errors.New("model not offered by this Kiro session")
	ErrRateLimit       = errors.New("Kiro rate limit reached")
	ErrQuota           = errors.New("Kiro monthly quota exhausted")
	errInvalidOption   = errors.New("Kiro rejected a session configuration value")
	errLoadRejected    = errors.New("Kiro could not restore the session")
	errNoPromptWritten = errors.New("Kiro process closed before prompt write")
)

type object = map[string]any

type packet struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code int `json:"code"`
	} `json:"error"`
}

// Each process has only one outstanding client request. Server-to-client calls
// can have overlapping IDs and must be handled even while waiting for a reply.
type rpc struct {
	in            io.Writer
	out           *bufio.Scanner
	nextID        int
	sessionID     string
	canLoad       bool
	loaded        bool
	promptPending bool
	turn          *Result
	bridge        *bridge
	accessToken   func() (accounts.Token, error)
}

func (r *rpc) call(method string, params object, result any, emit func(string) error) error {
	r.nextID++
	frame, err := json.Marshal(object{"jsonrpc": "2.0", "id": r.nextID, "method": method, "params": params})
	if err != nil {
		return err
	}
	// Only a zero-byte failure proves the old child could not start the turn.
	// A partial write or EOF while waiting for a response is never replayed.
	frame = append(frame, '\n')
	n, err := r.in.Write(frame)
	if err != nil || n != len(frame) {
		if n == 0 && method == "session/prompt" {
			return errNoPromptWritten
		}
		if err == nil {
			err = io.ErrShortWrite
		}
		return fmt.Errorf("write %s: %w", method, err)
	}
	r.promptPending = method == "session/prompt"
	for r.out.Scan() {
		var p packet
		if err := json.Unmarshal(r.out.Bytes(), &p); err != nil {
			return fmt.Errorf("invalid ACP frame during %s: %w", method, err)
		}
		if p.Method != "" {
			if err := r.handle(p, emit); err != nil {
				return err
			}
			continue
		}
		if string(p.ID) != strconv.Itoa(r.nextID) {
			return fmt.Errorf("unexpected ACP response during %s", method)
		}
		r.promptPending = false
		if p.Error != nil {
			// Never propagate untrusted error data (which may contain credentials or prompts).
			switch p.Error.Code {
			case -32000:
				return ErrAuth
			case -32602:
				if method == "session/set_config_option" {
					return errInvalidOption
				}
			}
			if method == "session/load" {
				// The server rejected the load before any prompt was submitted.
				return errLoadRejected
			}
			return fmt.Errorf("%s: ACP error %d", method, p.Error.Code)
		}
		if err := json.Unmarshal(p.Result, result); err != nil {
			return fmt.Errorf("invalid %s result: %w", method, err)
		}
		return nil
	}
	if err := r.out.Err(); err != nil {
		return fmt.Errorf("read %s: %w", method, err)
	}
	return fmt.Errorf("%s: %w", method, io.ErrUnexpectedEOF)
}

func (r *rpc) handle(p packet, emit func(string) error) error {
	if len(p.ID) != 0 {
		reply := object{"jsonrpc": "2.0", "id": p.ID}
		switch {
		case p.Method == "_kiro/auth/getAccessToken" && r.accessToken != nil:
			token, err := r.accessToken()
			if err != nil {
				reply["error"] = object{"code": -32000, "message": "Authentication required"}
				_ = json.NewEncoder(r.in).Encode(reply)
				return errors.Join(ErrAuth, err)
			}
			reply["result"] = token
		case p.Method == "session/request_permission":
			reply["result"] = object{"outcome": object{"outcome": "cancelled"}}
		default:
			reply["error"] = object{"code": -32601, "message": "Method not found"}
		}
		if err := json.NewEncoder(r.in).Encode(reply); err != nil {
			return err
		}
		if p.Method == "session/request_permission" && r.promptPending && r.bridge != nil {
			if call := r.bridge.permission(r.sessionID, p.Params); call != nil {
				r.turn.Call = call
				return errFunctionCall
			}
		}
		return nil
	}
	if p.Method == "_kiro/error/rate_limit" {
		var limit struct{ Reason string }
		if json.Unmarshal(p.Params, &limit) == nil && limit.Reason == "MONTHLY_REQUEST_COUNT" {
			return ErrQuota
		}
		return ErrRateLimit
	}
	if p.Method != "session/update" || !r.promptPending {
		return nil
	}
	var event struct {
		SessionID string `json:"sessionId"`
		Update    struct {
			Kind    string          `json:"sessionUpdate"`
			Content json.RawMessage `json:"content"`
			ID      string          `json:"toolCallId"`
			Input   json.RawMessage `json:"rawInput"`
			Meta    struct {
				Kiro json.RawMessage `json:"kiro"`
			} `json:"_meta"`
		} `json:"update"`
	}
	if err := json.Unmarshal(p.Params, &event); err != nil {
		return fmt.Errorf("invalid session/update: %w", err)
	}
	u := event.Update
	if event.SessionID != r.sessionID {
		return nil
	}
	var meta struct {
		Replay bool `json:"replay"`
	}
	if len(u.Meta.Kiro) > 0 {
		_ = json.Unmarshal(u.Meta.Kiro, &meta)
	}
	if meta.Replay {
		return nil
	}
	switch u.Kind {
	case "session_info_update":
		r.turn.metering(u.Meta.Kiro)
	case "tool_call", "tool_call_update":
		if r.bridge != nil && u.ID != "" && len(u.Input) > 0 && string(u.Input) != "null" {
			r.bridge.inputs[u.ID] = u.Input
		}
	}
	if u.Kind != "agent_message_chunk" || emit == nil {
		return nil
	}
	var block struct{ Type, Text string }
	if err := json.Unmarshal(u.Content, &block); err != nil {
		return fmt.Errorf("invalid message chunk: %w", err)
	}
	if block.Type == "text" && block.Text != "" {
		return emit(block.Text)
	}
	return nil
}
