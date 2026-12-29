package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"kiroacp/internal/accounts"
)

// Re-exec the test binary as a real stdio peer. No installed CLI or login needed.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "acp" {
		fakeCLI()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func fakeCLI() {
	args := []string{"acp", "--agent-engine=v3", "--workspace-trust=untrusted"}
	if os.Getenv("KIRO_TEST_AUTH") == "client" {
		args = append(args, "--auth-method=client")
		if os.Getenv("KIRO_API_KEY") != "" {
			os.Exit(16)
		}
	}
	if !slices.Equal(os.Args[1:], args) {
		os.Exit(2)
	}
	in, out := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	read := func() object {
		var req object
		if err := in.Decode(&req); err != nil {
			os.Exit(0)
		}
		if req["jsonrpc"] != "2.0" {
			os.Exit(3)
		}
		return req
	}
	model, effort, temp := "auto", "low", "1"
	var server, function string
	models := func() []object {
		opts := []object{{"id": "model", "currentValue": model, "options": []object{
			{"value": "auto"}, {"group": "more", "options": []object{{"value": "other"}}},
		}}}
		if model == "other" {
			opts = append(opts, object{"id": "effortLevel", "currentValue": effort, "options": []object{{"value": "low"}, {"value": "high"}}},
				object{"id": "temperature", "currentValue": temp, "options": []object{{"value": "1"}, {"value": "0.50"}}})
		}
		return opts
	}
	cwd, _ := os.Getwd()
	id := filepath.Base(cwd)
	for {
		req := read()
		params := req["params"].(object)
		resp := object{"jsonrpc": "2.0", "id": req["id"]}
		switch req["method"] {
		case "initialize":
			if os.Getenv("KIRO_TEST_AUTH") == "client" {
				out.Encode(object{"jsonrpc": "2.0", "method": "_kiro/auth/getAccessToken", "id": 0, "params": object{}})
				answer := read()
				token, _ := answer["result"].(object)
				if answer["id"] != float64(0) || len(token) != 4 || token["provider"] != "Google" || token["accessToken"] != "short-lived" || token["profileArn"] == "" || token["expiresAt"] == nil {
					os.Exit(17)
				}
			}
			if params["protocolVersion"] != float64(1) || len(params["clientCapabilities"].(object)) != 0 {
				os.Exit(4)
			}
			resp["result"] = object{"protocolVersion": 1, "agentCapabilities": object{
				"loadSession":        os.Getenv("KIRO_TEST_LOAD") != "",
				"promptCapabilities": object{"image": os.Getenv("KIRO_TEST_NO_IMAGES") == ""},
				"mcpCapabilities":    object{"http": true},
			}}
		case "session/load":
			if os.Getenv("KIRO_TEST_LOAD") == "" || params["cwd"] != cwd || params["mcpServers"] == nil {
				os.Exit(18)
			}
			switch params["sessionId"] {
			case "expired":
				resp["error"] = object{"code": -32602}
			case "unauthorized":
				resp["error"] = object{"code": -32000}
			case "wrong":
				resp["result"] = object{"sessionId": "not-requested"}
			default:
				id = params["sessionId"].(string)
				for _, u := range []object{
					{"sessionUpdate": "agent_message_chunk", "content": object{"type": "text", "text": "old reply"}},
					{"sessionUpdate": "session_info_update", "_meta": object{"kiro": object{"kind": "turn_completion", "tokenUsage": object{"inputTokens": 500, "outputTokens": 50}}}},
				} {
					out.Encode(object{"jsonrpc": "2.0", "method": "session/update", "params": object{"sessionId": id, "update": u}})
				}
				resp["result"] = object{"configOptions": models()} // no repeated ID on V3
			}
		case "session/new":
			servers := params["mcpServers"].([]any)
			if len(servers) > 1 || params["cwd"] != cwd || !filepath.IsAbs(cwd) {
				os.Exit(5)
			}
			if len(servers) == 1 {
				config := servers[0].(object)
				server = config["name"].(string)
				function = discoverTool(config)
			}
			if os.Getenv("KIRO_TEST_AUTH") == "required" {
				resp["error"] = object{"code": -32000, "message": "private info"}
			} else {
				resp["result"] = object{"sessionId": id, "configOptions": models()}
			}
		case "session/set_config_option":
			if params["sessionId"] != id {
				os.Exit(6)
			}
			switch params["configId"] {
			case "model":
				model = params["value"].(string)
			case "effortLevel":
				effort = params["value"].(string)
			case "temperature":
				temp = params["value"].(string)
			default:
				os.Exit(6)
			}
			resp["result"] = object{"configOptions": models()}
		case "session/prompt":
			if params["sessionId"] != id {
				os.Exit(7)
			}
			blocks := params["prompt"].([]any)
			prompt, _ := blocks[0].(object)["text"].(string)
			if prompt == "__image__" {
				image := blocks[1].(object)
				if effort != "high" || temp != "0.50" || image["type"] != "image" || image["mimeType"] != "image/png" || image["data"] != "aW1hZ2U=" {
					os.Exit(11)
				}
			}
			if server != "" {
				out.Encode(object{"jsonrpc": "2.0", "method": "session/update", "params": object{"sessionId": id, "update": object{"sessionUpdate": "tool_call", "toolCallId": "tc1", "rawInput": object{"city": "Paris", "__tool_use_purpose": "test"}}}})
				out.Encode(object{"jsonrpc": "2.0", "id": 10, "method": "session/request_permission", "params": object{
					"sessionId": id, "toolCall": object{"toolCallId": "tc1", "title": "untrusted title"},
					"_meta": object{"kiro": object{"mcpTool": object{"version": 1, "identity": object{"serverName": server, "toolName": function}}}},
				}})
				answer := read()
				if answer["result"].(object)["outcome"].(object)["outcome"] != "cancelled" {
					os.Exit(12)
				}
				read() // session/cancel
				return
			}
			if prompt == "__drop__" {
				return
			}
			out.Encode(object{"jsonrpc": "2.0", "id": req["id"], "method": "session/request_permission", "params": object{"sessionId": id}})
			answer := read()
			if answer["id"] != req["id"] || answer["result"].(object)["outcome"].(object)["outcome"] != "cancelled" {
				os.Exit(8)
			}
			out.Encode(object{"jsonrpc": "2.0", "id": "other", "method": "fs/read_text_file", "params": object{}})
			answer = read()
			if answer["id"] != "other" || answer["error"].(object)["code"] != float64(-32601) {
				os.Exit(9)
			}
			update := func(sid, kind, text string, replay bool) {
				out.Encode(object{"jsonrpc": "2.0", "method": "session/update", "params": object{"sessionId": sid,
					"update": object{"sessionUpdate": kind, "content": object{"type": "text", "text": text}, "_meta": object{"kiro": object{"replay": replay}}}}})
			}
			update("wrong", "agent_message_chunk", "wrong-session", false)
			update(id, "agent_thought_chunk", "thought", false)
			update(id, "agent_message_chunk", "history", true)
			update(id, "tool_call", "tool", false)
			update(id, "agent_message_chunk", model+":", false)
			if prompt == "__wait__" {
				cancel := read()
				if cancel["method"] == "session/cancel" && cancel["params"].(object)["sessionId"] == id && cancel["id"] == nil {
					_ = os.WriteFile(os.Getenv("KIRO_TEST_CANCEL"), []byte(id), 0600)
				}
				return
			}
			update(id, "agent_message_chunk", prompt, false)
			out.Encode(object{"jsonrpc": "2.0", "method": "session/update", "params": object{"sessionId": id, "update": object{
				"sessionUpdate": "session_info_update", "_meta": object{"kiro": object{"kind": "turn_completion", "promptTurnSummaries": []object{{"unit": "credit", "usage": 0.75}}}},
			}}})
			resp["result"] = object{"stopReason": "end_turn"}
		default:
			os.Exit(10)
		}
		out.Encode(resp)
	}
}

// Exercise the real per-request MCP endpoint, including authentication and
// schema discovery, from the subprocess rather than relying on a mocked method.
func discoverTool(config object) string {
	client := &http.Client{Timeout: 2 * time.Second}
	var name string
	for _, method := range []string{"initialize", "tools/list", "tools/call"} {
		req, err := http.NewRequest("POST", config["url"].(string), strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"`+method+`","params":{"protocolVersion":"2025-06-18"}}`))
		if err != nil {
			panic(err)
		}
		for _, h := range config["headers"].([]any) {
			header := h.(object)
			req.Header.Set(header["name"].(string), header["value"].(string))
		}
		resp, err := client.Do(req)
		if err != nil {
			panic(err)
		}
		var reply object
		err = json.NewDecoder(resp.Body).Decode(&reply)
		resp.Body.Close()
		if err != nil {
			panic(err)
		}
		switch method {
		case "initialize":
			if reply["result"].(object)["protocolVersion"] != "2025-06-18" {
				os.Exit(13)
			}
		case "tools/list":
			f := reply["result"].(object)["tools"].([]any)[0].(object)
			if f["inputSchema"].(object)["type"] != "object" {
				os.Exit(14)
			}
			name = f["name"].(string)
		case "tools/call":
			if reply["error"].(object)["code"] != float64(-32601) {
				os.Exit(15)
			}
		}
	}
	return name
}

func testClient(t *testing.T) (Client, context.Context) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return Client{Binary: exe}, ctx
}

func textRequest(model, text string) Request {
	return Request{Model: model, Prompt: []Block{Text(text)}}
}

func TestSession(t *testing.T) {
	client, ctx := testClient(t)
	ids, err := client.Models(ctx)
	if err != nil || !slices.Equal(ids, []string{DefaultModel, "auto", "other"}) {
		t.Fatalf("models %v: %v", ids, err)
	}
	var chunks []string
	result, err := client.Chat(ctx, textRequest("other", "hello\n你好"), func(s string) error { chunks = append(chunks, s); return nil })
	if err != nil || result.StopReason != "end_turn" || !slices.Equal(chunks, []string{"other:", "hello\n你好"}) {
		t.Fatalf("reason=%q chunks=%q err=%v", result.StopReason, chunks, err)
	}
	_, err = client.Chat(ctx, textRequest("unknown", "text"), nil)
	if !errors.Is(err, ErrModel) {
		t.Fatalf("unknown model: %v", err)
	}
	_, err = client.Chat(ctx, textRequest(DefaultModel, "__drop__"), nil)
	if err == nil {
		t.Fatal("transport EOF must not be reported as success")
	}
	t.Setenv("KIRO_TEST_AUTH", "required")
	_, err = client.Models(ctx)
	if !errors.Is(err, ErrAuth) || strings.Contains(err.Error(), "private info") {
		t.Fatalf("login error: %v", err)
	}
}

func TestSessionLoad(t *testing.T) {
	client, ctx := testClient(t)
	t.Setenv("KIRO_TEST_LOAD", "yes")
	first, err := client.Chat(ctx, textRequest("other", "initial"), nil)
	if err != nil || first.Session.ID == "" || first.Reused {
		t.Fatalf("new session: %+v %v", first, err)
	}
	for _, tc := range []struct {
		id, load, want string
		reused         bool
	}{
		{first.Session.ID, "yes", "other:delta", true},
		{"expired", "yes", "other:full", false},
		{first.Session.ID, "", "other:full", false},
	} {
		t.Setenv("KIRO_TEST_LOAD", tc.load)
		req := textRequest("other", "full")
		req.Resume.ID, req.Delta = tc.id, []Block{Text("delta")}
		var answer strings.Builder
		var announced bool
		req.OnSession = func(reused bool) { announced = reused == tc.reused }
		result, err := client.Chat(ctx, req, func(s string) error {
			if !announced {
				t.Fatal("session state must precede emission")
			}
			answer.WriteString(s)
			return nil
		})
		if err != nil || answer.String() != tc.want || result.Reused != tc.reused || (result.Session.ID == first.Session.ID) != tc.reused || result.Tokens != nil || result.Credits == nil || *result.Credits != 0.75 {
			t.Fatalf("load %+v: %q %+v %v", tc, answer.String(), result, err)
		}
	}
	t.Setenv("KIRO_TEST_LOAD", "yes")
	for _, id := range []string{"wrong", "unauthorized", first.Session.ID} {
		req := textRequest("other", "must not retry")
		req.Resume.ID, req.Delta = id, []Block{Text("__drop__")}
		_, err := client.Chat(ctx, req, func(string) error { t.Fatal("unsafe retry"); return nil })
		if err == nil || id == "unauthorized" && !errors.Is(err, ErrAuth) {
			t.Fatalf("unexpected error for %s: %v", id, err)
		}
	}
}

func TestClientOwnedAuth(t *testing.T) {
	client, ctx := testClient(t)
	path := filepath.Join(t.TempDir(), "accounts.json")
	data := `{"active":"one","accounts":[{"ID":"one","provider":"Google","profileArn":"arn:aws:codewhisperer:us-east-1:699475941385:profile/EHGA3GRVQMUK","accessToken":"short-lived","expiresAt":"2099-01-01T00:00:00Z","RefreshToken":"never-send","ClientSecret":"private"}]}`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := accounts.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	client.Accounts = store
	t.Setenv("KIRO_API_KEY", "must-not-leak")
	t.Setenv("KIRO_TEST_AUTH", "client")
	if _, err := client.Models(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Chat(ctx, textRequest(DefaultModel, "hello"), nil); err != nil {
		t.Fatal(err)
	}
	if err := store.Activate(""); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KIRO_TEST_AUTH", "")
	if _, err := client.Models(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestCancel(t *testing.T) {
	client, ctx := testClient(t)
	marker := filepath.Join(t.TempDir(), "cancelled")
	t.Setenv("KIRO_TEST_CANCEL", marker)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	_, err := client.Chat(ctx, textRequest(DefaultModel, "__wait__"), func(string) error { cancel(); return nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation: %v", err)
	}
	if data, err := os.ReadFile(marker); err != nil || !strings.HasPrefix(string(data), "kiroacp-") {
		t.Fatalf("missing session/cancel: %q %v", data, err)
	}
}

func TestConcurrentSessions(t *testing.T) {
	client, ctx := testClient(t)
	results := make(chan error, 4)
	for i := 0; i < cap(results); i++ {
		go func() {
			prompt := fmt.Sprint(i)
			var text strings.Builder
			_, err := client.Chat(ctx, textRequest(DefaultModel, prompt), func(s string) error { text.WriteString(s); return nil })
			if err == nil && text.String() != "auto:"+prompt {
				err = fmt.Errorf("unexpected text: %s", text.String())
			}
			results <- err
		}()
	}
	for i := 0; i < cap(results); i++ {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
}
