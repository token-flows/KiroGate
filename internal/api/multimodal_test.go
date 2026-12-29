package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"

	"kiroacp/internal/acp"
)

const pixel = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
const imagePart = `{"type":"image_url","image_url":{"url":"data:image/png;base64,` + pixel + `","detail":"auto"}}`

func parseTurn(body string) (acp.Request, error) {
	var req chatRequest
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		return acp.Request{}, err
	}
	return req.prompt(context.Background())
}

func TestImageContent(t *testing.T) {
	const single = `{"messages":[{"role":"user","content":[` + imagePart + `,{"type":"text","text":"compare"},` + imagePart + `]}]}`
	req, err := parseTurn(single)
	want := acp.Block{Type: "image", MimeType: "image/png", Data: pixel}
	if err != nil || len(req.Prompt) != 3 || req.Prompt[0] != want || req.Prompt[1] != acp.Text("compare") || req.Prompt[2] != want {
		t.Fatalf("image order: %+v %v", req.Prompt, err)
	}
	multi := strings.Replace(single, `[{"role":"user"`, `[{"role":"system","content":"test"},{"role":"user"`, 1)
	req, err = parseTurn(multi)
	if err != nil || len(req.Prompt) != 3 || !strings.Contains(req.Prompt[0].Text, "[image 1]compare[image 2]") || strings.Contains(req.Prompt[0].Text, pixel) || req.Prompt[2] != want {
		t.Fatalf("image history: %+v %v", req.Prompt, err)
	}
	for _, body := range []string{
		strings.ReplaceAll(single, "image/png", "image/jpeg"), strings.ReplaceAll(single, pixel, "%%%"),
		strings.ReplaceAll(single, pixel, "aGVsbG8="), strings.Replace(single, "user", "system", 1),
		strings.Replace(single, imagePart, strings.Repeat(imagePart+",", 9)+imagePart, 1),
	} {
		if _, err := parseTurn(body); err == nil {
			t.Error("invalid image request accepted")
		}
	}
	budget := 1
	if _, err := imageBlock(context.Background(), "data:image/png;base64,"+pixel, &budget); !errors.Is(err, errImageSize) {
		t.Fatalf("budget: %v", err)
	}
}

func TestImageNetworkRestrictions(t *testing.T) {
	for _, addr := range []string{"127.0.0.1", "::1", "::ffff:127.0.0.1", "169.254.169.254", "192.168.1.1", "10.1.2.3", "100.64.0.12", "fe80::1", "fc00::1", "64:ff9b::7f00:1", "224.0.0.1", "0.0.0.0"} {
		if publicImageIP(netip.MustParseAddr(addr)) {
			t.Errorf("allowed %q", addr)
		}
	}
	for _, url := range []string{"file:///tmp/picture", "http://example.org/pic", "https://example.org:8080/pic", "https://name:password@example.org/pic", "https://127.0.0.1/pic"} {
		if _, err := fetchImage(context.Background(), url, 100); err == nil || strings.Contains(err.Error(), "password") {
			t.Errorf("image validation failed for %s", url)
		}
	}
}

const tools = `"tools":[{"type":"function","function":{"name":"weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}},{"type":"function","function":{"name":"other"}}]`

func TestFunctionRequests(t *testing.T) {
	turn, err := parseTurn(`{` + user + `,` + tools + `,"tool_choice":{"type":"function","function":{"name":"weather"}},"reasoning_effort":"high","temperature":0,"max_tokens":1024}`)
	if err != nil || !turn.RequireTool || len(turn.Functions) != 1 || turn.Functions[0].Name != "weather" || turn.Effort != "high" || len(turn.Sampling) != 2 {
		t.Fatalf("tool choice: %+v %v", turn, err)
	}
	turn, err = parseTurn(`{` + user + `,` + tools + `,"tool_choice":"none"}`)
	if err != nil || len(turn.Functions) != 0 {
		t.Fatalf("none: %+v %v", turn, err)
	}
	const history = `{"messages":[{"role":"user","content":"weather"},{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"weather","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_1","content":"sunny"}]}`
	turn, err = parseTurn(history)
	if err != nil || !strings.Contains(turn.Prompt[0].Text, `"tool_call_id":"call_1"`) || !strings.Contains(turn.Prompt[0].Text, "sunny") {
		t.Fatalf("history: %+v %v", turn, err)
	}
	for _, body := range []string{strings.Replace(history, "call_1", "call_2", 1), `{` + user + `,"tool_choice":"required"}`, `{` + user + `,"temperature":3}`, `{` + user + `,"max_tokens":0}`, `{` + user + `,"top_p":-1}`, `{` + user + `,"max_tokens":1,"max_completion_tokens":2}`} {
		if _, err := parseTurn(body); err == nil {
			t.Errorf("invalid request accepted: %s", body)
		}
	}
}

type toolBackend struct{ chatFunc }

func (toolBackend) Chat(_ context.Context, req acp.Request, emit func(string) error) (acp.Result, error) {
	req.OnIgnored([]string{"top_p"})
	credit := 0.25
	return acp.Result{StopReason: "tool_calls", Call: &acp.Call{Name: "weather", Arguments: `{"city":"Paris"}`}, Credits: &credit, Tokens: &acp.Tokens{Prompt: 3, Completion: 1, Total: 4}}, nil
}

func TestLegacyFunction(t *testing.T) {
	const body = `{` + user + `,"functions":[{"name":"weather"}],"function_call":{"name":"weather"}}`
	turn, err := parseTurn(body)
	if err != nil || len(turn.Functions) != 1 || !turn.RequireTool {
		t.Fatalf("legacy request: %+v %v", turn, err)
	}
	h := New(toolBackend{}, "secret", time.Minute, 1)
	for _, input := range []string{body, strings.Replace(body, `"messages"`, `"stream":true,"messages"`, 1)} {
		w := request(h, "POST", route, input)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"finish_reason":"function_call"`) || !strings.Contains(w.Body.String(), `"function_call":{`) || strings.Contains(w.Body.String(), `"tool_calls"`) {
			t.Fatalf("legacy response: %s", w.Body)
		}
	}
	turn, err = parseTurn(`{"messages":[{"role":"user","content":"weather"},{"role":"assistant","content":null,"function_call":{"name":"weather","arguments":"{}"}},{"role":"function","name":"weather","content":"sunny"}]}`)
	if err != nil || !strings.Contains(turn.Prompt[0].Text, `"tool_call_id":"legacy_1"`) {
		t.Fatalf("legacy history: %+v %v", turn, err)
	}
}

func TestToolAndUsageResponses(t *testing.T) {
	h := New(toolBackend{}, "secret", time.Minute, 1)
	for _, opts := range []string{"", `,"stream":true`, `,"stream":true,"stream_options":{"include_usage":true}`} {
		w := request(h, "POST", route, `{`+user+`,`+tools+`,"top_p":0.5`+opts+`}`)
		body := w.Body.String()
		if w.Code != 200 || w.Header().Get("X-Kiro-Ignored-Parameters") != "top_p" || !strings.Contains(body, `"finish_reason":"tool_calls"`) || !strings.Contains(body, `"id":"call_`) || !strings.Contains(body, `"name":"weather"`) {
			t.Fatalf("tools: %d %s", w.Code, body)
		}
		usage := opts == "" || strings.Contains(opts, "include_usage")
		if strings.Contains(body, `"kiro_credits":0.25`) != usage || strings.Contains(body, `"total_tokens":4`) != usage {
			t.Fatalf("usage: %s", body)
		}
		if opts != "" && (!strings.HasSuffix(body, "data: [DONE]\n\n") || strings.Contains(body, `"choices":[]`) != usage) {
			t.Fatalf("stream: %s", body)
		}
	}
}
