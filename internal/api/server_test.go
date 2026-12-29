package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"kiroacp/internal/acp"
)

type chatFunc func(context.Context, string, string, func(string) error) (string, error)

func (f chatFunc) Chat(ctx context.Context, req acp.Request, emit func(string) error) (acp.Result, error) {
	reason, err := f(ctx, req.Model, req.Prompt[0].Text, emit)
	return acp.Result{StopReason: reason}, err
}
func (f chatFunc) Models(context.Context) ([]string, error) {
	return []string{acp.DefaultModel, "other"}, nil
}

const route = "/v1/chat/completions"
const user = `"messages":[{"role":"user","content":"hello"}]`

func request(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestChat(t *testing.T) {
	backend := chatFunc(func(_ context.Context, model, prompt string, emit func(string) error) (string, error) {
		if model != "other" || !strings.Contains(prompt, `"role":"assistant","content":"answer"`) || !strings.Contains(prompt, `"role":"user","content":"hello"`) {
			t.Fatalf("unexpected input: %s %s", model, prompt)
		}
		for _, text := range []string{"one", "\n二", "!"} {
			if err := emit(text); err != nil {
				return "", err
			}
		}
		return "max_tokens", nil
	})
	h := New(backend, "secret", time.Minute, 1)
	w := request(h, "POST", route, `{"model":"other","messages":[{"role":"system","content":"s"},{"role":"user","content":"question"},{"role":"assistant","content":"answer"},{"role":"user","content":[{"type":"text","text":"hel"},{"type":"text","text":"lo"}]}]}`)
	var response struct {
		ID, Model, Object string
		Choices           []struct {
			Message message
			Reason  string `json:"finish_reason"`
		}
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &response) != nil || len(response.Choices) != 1 || response.Object != "chat.completion" || response.Model != "other" || !strings.HasPrefix(response.ID, "chatcmpl-") || response.Choices[0].Message.Role != "assistant" || response.Choices[0].Message.Content != "one\n二!" || response.Choices[0].Reason != "length" {
		t.Fatalf("response %d: %s", w.Code, w.Body)
	}
}

func TestRequestValidation(t *testing.T) {
	h := New(chatFunc(nil), "secret", time.Minute, 1)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", route, nil))
	if w.Code != 401 {
		t.Fatalf("authentication: %d", w.Code)
	}
	for _, body := range []string{`{`, `{}`, `{} {}`, `{"messages":[{"role":"user","content":[{"type":"image_url"}]}]}`, `{"messages":[{"role":"tool","content":"x"}]}`, `{"messages":[{"role":"user","content":null}]}`, `{` + user + `,"tools":[{}]}`, `{` + user + `,"stop":[""]}`, `{` + user + `,"n":2}`, `{` + user + `,"response_format":{"type":"json_object"}}`} {
		w = request(h, "POST", route, body)
		if w.Code != 400 || !strings.Contains(w.Body.String(), `"invalid_request_error"`) {
			t.Errorf("%q => %d %s", body, w.Code, w.Body)
		}
	}
	if w = request(h, "POST", route, strings.Repeat("x", maxRequestBytes+1)); w.Code != 413 {
		t.Errorf("too large: %d", w.Code)
	}
	if w = request(h, "GET", "/v1/models", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"id":"other"`) {
		t.Errorf("models: %s", w.Body)
	}
}

func TestSSEStopAndErrors(t *testing.T) {
	for _, tc := range []struct {
		reason, stop, want string
		fail               bool
	}{
		{"end_turn", "结束", `"finish_reason":"stop"`, false},
		{"refusal", "结束!", `"finish_reason":"content_filter"`, false},
		{"", "结束!", `"code":"kiro_error"`, true},
	} {
		backend := chatFunc(func(_ context.Context, model, prompt string, emit func(string) error) (string, error) {
			if model != acp.DefaultModel || prompt != "hello" {
				t.Fatal("single prompt changed")
			}
			for _, chunk := range []string{"a结", "束"} {
				if err := emit(chunk); err != nil {
					return "", err
				}
			}
			if tc.fail {
				return "", errors.New("upstream closed")
			}
			return tc.reason, nil
		})
		w := request(New(backend, "secret", time.Minute, 1), "POST", route, `{`+user+`,"stream":true,"stop":"`+tc.stop+`"}`)
		body := w.Body.String()
		if w.Code != 200 || !w.Flushed || !strings.Contains(body, `"role":"assistant"`) || !strings.Contains(body, `"content":"a"`) || !strings.Contains(body, tc.want) || !strings.HasSuffix(body, "data: [DONE]\n\n") || strings.Contains(body, "upstream closed") {
			t.Errorf("invalid stream: %s", body)
		}
		if strings.Contains(body, "结束") != (tc.reason == "refusal") {
			t.Errorf("bad stop handling: %s", body)
		}
	}
}

func TestStatusBeforeStream(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code int
	}{{acp.ErrAuth, 503}, {acp.ErrModel, 404}, {acp.ErrRateLimit, 429}, {context.DeadlineExceeded, 504}, {io.ErrUnexpectedEOF, 502}} {
		h := New(chatFunc(func(context.Context, string, string, func(string) error) (string, error) { return "", tc.err }), "secret", time.Minute, 1)
		w := request(h, "POST", route, `{`+user+`,"stream":true}`)
		if w.Code != tc.code || !json.Valid(w.Body.Bytes()) {
			t.Fatalf("%v => %d %s", tc.err, w.Code, w.Body)
		}
	}
}

// Verify delivery before the backend returns, backpressure, and disconnect cancellation
// through a real HTTP connection, not just a buffered ResponseRecorder.
func TestLiveStream(t *testing.T) {
	cancelled := make(chan struct{})
	h := New(chatFunc(func(ctx context.Context, _, _ string, emit func(string) error) (string, error) {
		if err := emit("live"); err != nil {
			return "", err
		}
		<-ctx.Done()
		close(cancelled)
		return "", ctx.Err()
	}), "secret", 10*time.Second, 1)
	ts := httptest.NewServer(h)
	defer ts.Close()
	client := ts.Client()
	client.Timeout = 3 * time.Second
	r, err := http.NewRequest("POST", ts.URL+route, strings.NewReader(`{`+user+`,"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer secret")
	resp, err := client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	reader := bufio.NewScanner(resp.Body)
	for reader.Scan() && !strings.Contains(reader.Text(), `"content":"live"`) {
	}
	if reader.Err() != nil || !strings.Contains(reader.Text(), `"content":"live"`) {
		t.Fatal("chunk was not flushed before completion")
	}
	if w := request(h, "GET", "/v1/models", ""); w.Code != 429 {
		t.Fatalf("concurrency: %d", w.Code)
	}
	resp.Body.Close()
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("backend not cancelled on disconnect")
	}
}
