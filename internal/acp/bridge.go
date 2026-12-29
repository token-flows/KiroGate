package acp

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"slices"
	"time"
)

var errFunctionCall = errors.New("return function call to client")

// Expose only this request's function schemas over stateless MCP. Kiro asks for
// consent before execution in an untrusted workspace: capture the arguments at
// that boundary, never grant consent or run a caller-supplied function here.
type bridge struct {
	name      string
	config    object
	close     func() error
	functions []Function
	inputs    map[string]json.RawMessage
	listed    chan struct{}
}

func startBridge(functions []Function, name string) (*bridge, error) {
	var key [38]byte
	if _, err := rand.Read(key[:]); err != nil {
		return nil, err
	}
	token := "Bearer " + hex.EncodeToString(key[6:])
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	if name == "" {
		name = "kiroacp-" + hex.EncodeToString(key[:6])
	}
	b := &bridge{name: name, functions: functions, inputs: make(map[string]json.RawMessage), listed: make(chan struct{}, 1), config: object{
		"name": name, "type": "http", "url": "http://" + listener.Addr().String() + "/mcp",
		"headers": []object{{"name": "Authorization", "value": token}},
	}}
	server := &http.Server{ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, MaxHeaderBytes: 16 << 10}
	server.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/mcp" || req.Host != listener.Addr().String() || req.Header.Get("Origin") != "" || subtle.ConstantTimeCompare([]byte(req.Header.Get("Authorization")), []byte(token)) != 1 {
			w.WriteHeader(403)
			return
		}
		if req.Method != "POST" {
			w.WriteHeader(405)
			return
		}
		var p packet
		if json.NewDecoder(http.MaxBytesReader(w, req.Body, 1<<20)).Decode(&p) != nil {
			w.WriteHeader(400)
			return
		}
		if len(p.ID) == 0 {
			w.WriteHeader(202)
			return
		}
		resp := object{"jsonrpc": "2.0", "id": p.ID}
		switch p.Method {
		case "initialize":
			var params struct {
				Version string `json:"protocolVersion"`
			}
			_ = json.Unmarshal(p.Params, &params)
			version := params.Version
			switch version {
			case "2025-03-26", "2025-06-18", "2025-11-25":
			default:
				version = "2025-11-25"
			}
			resp["result"] = object{"protocolVersion": version, "capabilities": object{"tools": object{}}, "serverInfo": object{"name": name, "version": "1.0.0"}}
		case "ping":
			resp["result"] = object{}
		case "tools/list":
			resp["result"] = object{"tools": functions}
		default:
			resp["error"] = object{"code": -32601, "message": "No tool execution on this server"}
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(resp); err == nil && p.Method == "tools/list" {
			if http.NewResponseController(w).Flush() == nil {
				select {
				case b.listed <- struct{}{}:
				default:
				}
			}
		}
	})
	b.close = server.Close
	go server.Serve(listener)
	return b, nil
}

// A human-readable tool title or matching function name is not sufficient:
// require Kiro's server identity and the current session, then match rawInput by ID.
func (b *bridge) permission(session string, raw json.RawMessage) *Call {
	var p struct {
		SessionID string `json:"sessionId"`
		ToolCall  struct {
			ID    string          `json:"toolCallId"`
			Input json.RawMessage `json:"rawInput"`
		} `json:"toolCall"`
		Meta struct {
			Kiro struct {
				MCP struct {
					Version int `json:"version"`
					Names   struct {
						Server string `json:"serverName"`
						Tool   string `json:"toolName"`
					} `json:"identity"`
				} `json:"mcpTool"`
			} `json:"kiro"`
		} `json:"_meta"`
	}
	if json.Unmarshal(raw, &p) != nil || p.SessionID != session || p.ToolCall.ID == "" {
		return nil
	}
	m := p.Meta.Kiro.MCP
	if m.Version != 1 || m.Names.Server != b.name || !slices.ContainsFunc(b.functions, func(f Function) bool { return f.Name == m.Names.Tool }) {
		return nil
	}
	input := p.ToolCall.Input
	if len(input) == 0 || string(input) == "null" {
		input = b.inputs[p.ToolCall.ID]
	}
	if len(input) == 0 {
		// Do not invent empty arguments if the model input was not forwarded.
		return nil
	}
	var args map[string]json.RawMessage
	if json.Unmarshal(input, &args) != nil || args == nil {
		return nil
	}
	delete(args, "__tool_use_purpose")
	encoded, err := json.Marshal(args)
	if err != nil {
		return nil
	}
	return &Call{Name: m.Names.Tool, Arguments: string(encoded)}
}
