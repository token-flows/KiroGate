package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"kiroacp/internal/acp"
)

const responsesPath = "/v1/responses"
const responseBody = `{"model":"other","input":"hello"}`
const weatherTool = `{"type":"function","name":"weather","description":"Forecast","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}`

type responseBackend struct {
	chatFunc
	run func(acp.Request, func(string) error) (acp.Result, error)
}

func (b responseBackend) Chat(_ context.Context, req acp.Request, emit func(string) error) (acp.Result, error) {
	return b.run(req, emit)
}

// Like the two clients, check both the named SSE event and its JSON payload.
func responseEvents(t *testing.T, w *httptest.ResponseRecorder) []object {
	t.Helper()
	body := w.Body.String()
	if w.Code != 200 || !w.Flushed || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") || !strings.HasSuffix(body, "\n\n") || strings.Contains(body, "[DONE]") {
		t.Fatalf("not a Responses stream: %d %s", w.Code, body)
	}
	var events []object
	for i, frame := range strings.Split(strings.TrimSuffix(body, "\n\n"), "\n\n") {
		name, data, ok := strings.Cut(frame, "\ndata: ")
		var event object
		if !ok || json.Unmarshal([]byte(data), &event) != nil || name != "event: "+fmt.Sprint(event["type"]) || event["sequence_number"] != float64(i) {
			t.Fatalf("bad event %d: %s", i, frame)
		}
		events = append(events, event)
	}
	return events
}

func TestResponsesTextJSON(t *testing.T) {
	b := responseBackend{run: func(req acp.Request, emit func(string) error) (acp.Result, error) {
		if len(req.Prompt) != 1 || req.Prompt[0] != acp.Text("hello") || req.Effort != "" {
			t.Fatal(req.Prompt)
		}
		return acp.Result{StopReason: "end_turn", Tokens: &acp.Tokens{Prompt: 4, Completion: 1, Total: 5, Details: &acp.PromptDetails{Cached: 0}}}, emit("world")
	}}
	w := request(New(b, "secret", time.Minute, 1), "POST", responsesPath, `{"model":"other","input":"hello","metadata":{"trace":"example"},"reasoning":{"effort":"none"}}`)
	var data object
	if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") || json.Unmarshal(w.Body.Bytes(), &data) != nil {
		t.Fatal(w.Code, w.Body.String())
	}
	if data["status"] != "completed" || data["object"] != "response" || data["metadata"].(object)["trace"] != "example" || data["output"].([]any)[0].(object)["content"].([]any)[0].(object)["text"] != "world" || data["usage"].(object)["input_tokens_details"].(object)["cached_tokens"] != 0.0 {
		t.Fatal(data)
	}
}

func TestResponsesPiStream(t *testing.T) {
	// pi sends two untyped messages, flat function tools and optional reasoning
	// hints. Do not reuse operational prompts from real request logs in tests.
	body := `{"model":"claude-opus-5.5","input":[{"role":"developer","content":"rules"},{"role":"user","content":[{"type":"input_text","text":"hello"}]}],"stream":true,"store":false,"prompt_cache_key":"pi-thread","reasoning":{"effort":"high","summary":"auto"},"include":["reasoning.encrypted_content"],"max_output_tokens":500,"tools":[` + weatherTool + `]}`
	b := responseBackend{run: func(req acp.Request, emit func(string) error) (acp.Result, error) {
		if req.Model != "claude-opus-5.5" || req.Effort != "high" || req.Sampling["max_completion_tokens"] != 500 || len(req.Functions) != 1 || req.Functions[0].Name != "weather" || req.RequireTool || !strings.Contains(req.Prompt[1].Text, `"role":"developer","content":"rules"`) || !strings.Contains(req.Prompt[1].Text, `"content":"hello"`) {
			t.Fatalf("input: %+v", req)
		}
		req.OnIgnored([]string{"max_completion_tokens"})
		for _, s := range []string{"hello\n", "世界"} {
			if err := emit(s); err != nil {
				t.Fatal(err)
			}
		}
		credits := 0.25
		return acp.Result{StopReason: "end_turn", Credits: &credits, Tokens: &acp.Tokens{Prompt: 100, Completion: 5, Total: 105, Details: &acp.PromptDetails{Cached: 79}}}, nil
	}}
	w := request(New(b, "secret", time.Minute, 1), "POST", responsesPath, body)
	events := responseEvents(t, w)
	want := []string{"response.created", "response.in_progress", "response.output_item.added", "response.content_part.added", "response.output_text.delta", "response.output_text.delta", "response.output_text.done", "response.content_part.done", "response.output_item.done", "response.completed"}
	var types []string
	for _, e := range events {
		types = append(types, e["type"].(string))
	}
	if !slices.Equal(types, want) || w.Result().Header.Get("X-Kiro-Ignored-Parameters") != "max_output_tokens" {
		t.Fatal(types, w.Result().Header)
	}
	res := events[9]["response"].(object)
	if res["object"] != "response" || !strings.HasPrefix(res["id"].(string), "resp_") || res["id"] != events[0]["response"].(object)["id"] || res["model"] != "claude-opus-5.5" || res["status"] != "completed" || res["kiro_credits"] != 0.25 || res["choices"] != nil {
		t.Fatal(res)
	}
	msg := res["output"].([]any)[0].(object)
	for _, index := range []int{2, 8} {
		if events[index]["item"].(object)["id"] != msg["id"] {
			t.Fatal("item id changed")
		}
	}
	for _, e := range events[3:8] {
		if e["item_id"] != msg["id"] || e["output_index"] != 0.0 || e["content_index"] != 0.0 {
			t.Fatal(e)
		}
	}
	text := events[4]["delta"].(string) + events[5]["delta"].(string)
	if text != "hello\n世界" || events[6]["text"] != text || msg["content"].([]any)[0].(object)["text"] != text {
		t.Fatal(msg)
	}
	u := res["usage"].(object)
	if u["input_tokens"] != 100.0 || u["output_tokens"] != 5.0 || u["total_tokens"] != 105.0 || u["input_tokens_details"].(object)["cached_tokens"] != 79.0 || u["prompt_tokens"] != nil {
		t.Fatal(u)
	}
}

func TestResponsesToolsRoundTrip(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, preamble := range []bool{false, true} {
			b := responseBackend{run: func(req acp.Request, emit func(string) error) (acp.Result, error) {
				if !req.RequireTool || len(req.Functions) != 1 || req.Functions[0].Name != "weather" {
					t.Fatal(req.Functions)
				}
				if preamble {
					if err := emit("checking"); err != nil {
						t.Fatal(err)
					}
				}
				return acp.Result{StopReason: "tool_calls", Call: &acp.Call{Name: "weather", Arguments: `{"city":"Paris"}`}}, nil
			}}
			body := fmt.Sprintf(`{"model":"other","input":"forecast","tools":[%s,{"type":"function","name":"second"}],"tool_choice":{"type":"function","name":"weather"},"stream":%t}`, weatherTool, stream)
			w := request(New(b, "secret", time.Minute, 1), "POST", responsesPath, body)
			var resp object
			var events []object
			if stream {
				events = responseEvents(t, w)
				resp = events[len(events)-1]["response"].(object)
			} else if json.Unmarshal(w.Body.Bytes(), &resp) != nil || w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			outputs := resp["output"].([]any)
			index := len(outputs) - 1
			if (index == 1) != preamble || index > 1 || resp["status"] != "completed" {
				t.Fatal(outputs)
			}
			call := outputs[index].(object)
			if call["type"] != "function_call" || call["name"] != "weather" || call["arguments"] != `{"city":"Paris"}` || !strings.HasPrefix(call["id"].(string), "fc_") || !strings.HasPrefix(call["call_id"].(string), "call_") {
				t.Fatal(call)
			}
			if stream {
				seq := events[len(events)-5:]
				if seq[0]["item"].(object)["arguments"] != "" || seq[1]["type"] != "response.function_call_arguments.delta" || seq[1]["delta"] != call["arguments"] || seq[2]["type"] != "response.function_call_arguments.done" || seq[2]["arguments"] != call["arguments"] || seq[3]["type"] != "response.output_item.done" || seq[3]["item"].(object)["id"] != call["id"] {
					t.Fatal(seq)
				}
				for _, e := range seq[:4] {
					if e["output_index"] != float64(index) {
						t.Fatal(e)
					}
				}
			}
			history := append([]any{object{"role": "user", "content": "forecast"}}, outputs...)
			history = append(history, object{"type": "function_call_output", "call_id": call["call_id"], "output": []object{{"type": "input_text", "text": "sunny"}}})
			next, _ := json.Marshal(object{"model": "other", "input": history})
			backend := chatFunc(func(_ context.Context, model, prompt string, emit func(string) error) (string, error) {
				if !strings.Contains(prompt, `"tool_call_id":"`+call["call_id"].(string)+`"`) || !strings.Contains(prompt, "sunny") {
					t.Fatal(prompt)
				}
				return "end_turn", emit("done")
			})
			if w := request(New(backend, "secret", time.Minute, 1), "POST", responsesPath, string(next)); w.Code != 200 || !strings.Contains(w.Body.String(), `"text":"done"`) {
				t.Fatal(w.Body.String())
			}
		}
	}
}

func TestResponsesContent(t *testing.T) {
	const image = `{"type":"input_image","image_url":"data:image/png;base64,` + pixel + `"}`
	for _, input := range []string{
		`[{"role":"user","content":[{"type":"input_text","text":"look"},` + image + `]}]`,
		`[{"role":"user","content":"look"},{"type":"reasoning","encrypted_content":"private-thinking"},{"type":"function_call","name":"render","call_id":"a","arguments":"{}"},{"type":"function_call_output","call_id":"a","output":[` + image + `]}]`,
	} {
		var in responsesRequest
		if err := json.Unmarshal([]byte(`{"instructions":"rules","model":"other","input":`+input+`}`), &in); err != nil {
			t.Fatal(err)
		}
		req, err := in.chatRequest()
		if err != nil {
			t.Fatal(err)
		}
		turn, err := req.prompt(context.Background())
		if err != nil || len(turn.Prompt) != 2 || turn.Prompt[1].Data != pixel || strings.Contains(turn.Prompt[0].Text, "private-thinking") || !strings.Contains(turn.Prompt[0].Text, "rules") {
			t.Fatalf("%+v %v", turn, err)
		}
	}
}

func TestResponsesValidation(t *testing.T) {
	s := New(chatFunc(nil), "secret", time.Minute, 1)
	if w := withKey(s, "bad", "POST", responsesPath, responseBody); w.Code != 401 {
		t.Fatal(w.Code)
	}
	for _, body := range []string{
		`{`, `{}`, `{"input":"missing model"}`, `{"model":"other"}`, `{"model":"other","input":null}`, `{"model":"other","input":[]}`,
		`{"model":"other","input":[{"role":"tool","content":"no"}]}`,
		`{"model":"other","input":[{"type":"item_reference","id":"a"}]}`,
		`{"model":"other","input":[{"role":"user","content":[{"type":"input_file"}]}]}`,
		`{"model":"other","input":[{"role":"user","content":[{"type":"input_image","image_url":"https://127.0.0.1/t"}]}]}`,
		`{"model":"other","input":[{"role":"user","content":"hi"},{"type":"function_call_output","call_id":"not-a-call","output":"x"}]}`,
		`{"model":"other","input":"a","previous_response_id":"resp_1"}`,
		`{"model":"other","input":"a","conversation":"conv_a"}`,
		`{"model":"other","input":"a","store":true}`,
		`{"model":"other","input":"a","background":true}`,
		`{"model":"other","input":"a","tools":[{"type":"web_search"}]}`,
		`{"model":"other","input":"a","tool_choice":{"type":"function","name":"missing"}}`,
		`{"model":"other","input":"a","max_output_tokens":-2}`,
		`{"model":"other","input":"a","text":{"format":{"type":"json_schema"}}}`,
	} {
		if w := request(s, "POST", responsesPath, body); w.Code != 400 || !strings.Contains(w.Body.String(), `"invalid_request_error"`) {
			t.Fatal(body, w.Code, w.Body.String())
		}
	}
	r := httptest.NewRequest("POST", responsesPath, strings.NewReader(responseBody))
	r.ContentLength = maxRequestBytes + 1
	r.Header.Set("Authorization", "Bearer secret")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != 413 {
		t.Fatal(w.Code)
	}
}

func TestResponsesTerminalStates(t *testing.T) {
	for _, tc := range []struct {
		reason, status, detail string
		failure                error
	}{
		{"max_tokens", "incomplete", "max_output_tokens", nil}, {"refusal", "incomplete", "content_filter", nil}, {"", "failed", "kiro_error", errors.New("private upstream details")},
	} {
		backend := chatFunc(func(_ context.Context, _, _ string, emit func(string) error) (string, error) {
			if err := emit("partial"); err != nil {
				t.Fatal(err)
			}
			return tc.reason, tc.failure
		})
		s := New(backend, "secret", time.Minute, 1)
		w := request(s, "POST", responsesPath, `{"model":"other","input":"x","stream":true}`)
		events := responseEvents(t, w)
		last := events[len(events)-1]
		result := last["response"].(object)
		if last["type"] != "response."+tc.status || result["status"] != tc.status || !strings.Contains(w.Body.String(), tc.detail) || strings.Contains(w.Body.String(), "private upstream") || strings.Contains(w.Body.String(), "response.completed") {
			t.Fatal(w.Body.String())
		}
	}
	s := New(chatFunc(func(context.Context, string, string, func(string) error) (string, error) { return "", acp.ErrRateLimit }), "secret", time.Minute, 1)
	if w := request(s, "POST", responsesPath, `{"model":"other","input":"x","stream":true}`); w.Code != 429 || !json.Valid(w.Body.Bytes()) {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestResponsesSettlementAndAffinity(t *testing.T) {
	backend := &sessionBackend{}
	s := adminServer(t, backend, 1, filepath.Join(t.TempDir(), "concurrency.json"))
	id, key := createKey(t, s, `{"name":"pi","boundCredentialIds":["cli"]}`)
	ask := func(token, history string) *httptest.ResponseRecorder {
		return withKey(s, token, "POST", responsesPath, `{"model":"other","prompt_cache_key":"thread","stream":true,"input":[`+history+`]}`)
	}
	const original = `{"role":"user","content":"hello"}`
	const history = original + `,{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok!"}]},{"role":"user","content":"next"}`
	if w := ask(key, original); w.Code != 200 || strings.Contains(w.Body.String(), `"input_tokens":`) {
		t.Fatal(w.Body.String())
	}
	if w := ask("proxy", history); w.Header().Get("X-Kiro-Session") != "new" {
		t.Fatal("session crossed key scope")
	}
	w := ask(key, history)
	if w.Header().Get("X-Kiro-Session") != "reused" || !strings.Contains(w.Body.String(), `"input_tokens_details":{"cached_tokens":80}`) || strings.Contains(w.Body.String(), "private-id-") || backend.calls[2].Delta[0].Text != "next" {
		t.Fatal(w.Body.String())
	}
	k := s.keys.keys[id]
	if k.Totals.Requests != 2 || k.Totals.ReusedSessions != 1 || k.Totals.CachedTokens != 80 || k.Recent[0].AccountID != "cli" || len(backend.calls) != 3 {
		t.Fatal(k.Totals)
	}
	s.ReportEstimates.Store(true)
	if w := ask(key, original); !strings.Contains(w.Body.String(), `"tokens_estimated":true`) || !strings.Contains(w.Body.String(), `"input_tokens":`) {
		t.Fatal(w.Body.String())
	}
}

func TestResponsesForwardedSessionBoundaries(t *testing.T) {
	backend := &sessionBackend{}
	s := New(backend, "secret", time.Minute, 1)
	ask := func(session, thread, history, want string) {
		t.Helper()
		r := httptest.NewRequest("POST", responsesPath, strings.NewReader(`{"model":"other","prompt_cache_key":"shared","input":[`+history+`]}`))
		r.Header.Set("Authorization", "Bearer secret")
		r.Header.Set("Session-Id", session)
		r.Header.Set("Thread-Id", thread)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != 200 || w.Header().Get("X-Kiro-Session") != want {
			t.Fatal(w.Code, w.Header())
		}
	}
	ask("tenant-a", "main", initialHistory, "new")
	ask("tenant-b", "main", continuedHistory, "new")
	ask("tenant-a", "branch", continuedHistory, "new")
	ask("tenant-a", "main", continuedHistory, "reused")
}

func TestResponsesFailoverAndBudget(t *testing.T) {
	s, backend := poolServer(t)
	backend.fail = acp.ErrRateLimit
	id, token := createKey(t, s, `{"name":"pi","boundCredentialIds":["a","b"],"spendingLimit":0.75}`)
	w := withKey(s, token, "POST", responsesPath, responseBody)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"kiro_credits":0.75`) || !slices.Equal(backend.calls, []string{"first", "second"}) {
		t.Fatal(w.Code, w.Body.String(), backend.calls)
	}
	if k := s.keys.keys[id]; k.Totals.Requests != 1 || k.Recent[0].AccountID != "b" || k.Totals.CreditsNanos != 750000000 {
		t.Fatal("incorrect failover settlement")
	}
	for _, endpoint := range []string{responsesPath, route} {
		if w := withKey(s, token, "POST", endpoint, responseBody); w.Code != 403 || !strings.Contains(w.Body.String(), "key_exhausted") {
			t.Fatal("budget bypass", w.Code)
		}
	}
}

func TestResponsesLiveStream(t *testing.T) {
	cancelled := make(chan struct{})
	b := chatFunc(func(ctx context.Context, _, _ string, emit func(string) error) (string, error) {
		defer close(cancelled)
		if err := emit("live"); err != nil {
			return "", err
		}
		<-ctx.Done()
		return "", ctx.Err()
	})
	s := New(b, "secret", 10*time.Second, 1)
	ts := httptest.NewServer(s)
	defer ts.Close()
	r, _ := http.NewRequest("POST", ts.URL+responsesPath, strings.NewReader(`{"model":"other","input":"hi","stream":true}`))
	r.Header.Set("Authorization", "Bearer secret")
	client := ts.Client()
	client.Timeout = 4 * time.Second
	resp, err := client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	reader := bufio.NewScanner(resp.Body)
	for reader.Scan() && !strings.Contains(reader.Text(), `"delta":"live"`) {
	}
	if reader.Err() != nil || !strings.Contains(reader.Text(), `"delta":"live"`) {
		t.Fatal("delta not flushed before completion")
	}
	if w := request(s, "POST", route, `{`+user+`}`); w.Code != 429 {
		t.Fatal("separate concurrency limits")
	}
	resp.Body.Close()
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("disconnect did not cancel ACP")
	}
}
