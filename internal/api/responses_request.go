package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"kiroacp/internal/acp"
)

// Responses inputs are not Chat messages. In particular calls and their
// outputs are separate items, and function definitions are flat.
type responsesRequest struct {
	Model           string          `json:"model"`
	Input           json.RawMessage `json:"input"`
	Instructions    string          `json:"instructions"`
	Stream          bool            `json:"stream"`
	User            string          `json:"user"`
	PromptCacheKey  string          `json:"prompt_cache_key"`
	MaxOutputTokens *int            `json:"max_output_tokens"`
	Temperature     *float64        `json:"temperature"`
	TopP            *float64        `json:"top_p"`
	Reasoning       struct {
		Effort string `json:"effort"`
	} `json:"reasoning"`
	Text struct {
		Format struct {
			Type string `json:"type"`
		} `json:"format"`
	} `json:"text"`
	Tools        []responseTool    `json:"tools"`
	ToolChoice   json.RawMessage   `json:"tool_choice"`
	Metadata     map[string]string `json:"metadata"`
	PreviousID   string            `json:"previous_response_id"`
	Conversation json.RawMessage   `json:"conversation"`
	Background   bool              `json:"background"`
	Store        bool              `json:"store"`
}

type responseTool struct {
	Type string `json:"type"`
	functionDefinition
}

type responseInput struct {
	Type      string          `json:"type"`
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	Name      string          `json:"name"`
	CallID    string          `json:"call_id"`
	Arguments string          `json:"arguments"`
	Output    json.RawMessage `json:"output"`
	Tools     []responseTool  `json:"tools"`
}

func (s *Server) responses(w http.ResponseWriter, r *http.Request) {
	body := readChatBody(w, r)
	if body == nil {
		return
	}
	var in responsesRequest
	if json.Unmarshal(body, &in) != nil {
		writeJSON(w, 400, apiError("invalid_request_error", "invalid_json", "Invalid Responses request JSON."))
		return
	}
	req, err := in.chatRequest()
	if err != nil {
		writeJSON(w, 400, apiError("invalid_request_error", "invalid_request", err.Error()))
		return
	}
	// pi and TokenFlows send Session-Id (without the X- prefix). TokenFlows
	// scopes it to its own API key; two callers can share a gateway key and
	// identical histories. Preserve thread boundaries and any explicit hints.
	if session, thread := r.Header.Get("Session-Id"), r.Header.Get("Thread-Id"); session != "" || thread != "" {
		hint, _ := json.Marshal([]string{session, thread, r.Header.Get("X-Session-ID")})
		r = r.Clone(r.Context())
		r.Header.Set("X-Session-ID", digestKey(string(hint)))
	}
	s.runChat(w, r, req, &in)
}

func (in *responsesRequest) chatRequest() (chatRequest, error) {
	req := chatRequest{Model: in.Model, Stream: in.Stream, User: in.User, PromptCacheKey: in.PromptCacheKey,
		Effort: in.Reasoning.Effort, MaxCompletionTokens: in.MaxOutputTokens, Temperature: in.Temperature, TopP: in.TopP, ToolChoice: in.ToolChoice}
	// Responses streams always carry available usage on the terminal event.
	req.StreamOptions.IncludeUsage = true
	if req.Effort == "none" {
		req.Effort = ""
	}
	if len(in.Metadata) > 16 {
		return req, errors.New("metadata supports at most 16 entries")
	}
	for k, v := range in.Metadata {
		if utf8.RuneCountInString(k) > 64 || utf8.RuneCountInString(v) > 512 {
			return req, errors.New("metadata keys and values are limited to 64 and 512 characters")
		}
	}
	if strings.TrimSpace(in.Model) == "" {
		return req, errors.New("model is required")
	}
	if in.MaxOutputTokens != nil && *in.MaxOutputTokens <= 0 {
		return req, errors.New("max_output_tokens must be positive")
	}
	if in.PreviousID != "" || len(in.Conversation) > 0 && string(in.Conversation) != "null" {
		return req, errors.New("previous_response_id and conversation are unsupported; send full history in input")
	}
	if in.Store || in.Background {
		return req, errors.New("stored and background responses are unsupported; set store and background to false")
	}
	if format := in.Text.Format.Type; format != "" && format != "text" {
		return req, errors.New("only text.format.type=text is supported")
	}
	if strings.TrimSpace(in.Instructions) != "" {
		text, _ := json.Marshal(in.Instructions)
		req.Messages = append(req.Messages, requestMessage{Role: "system", Content: text})
	}
	if len(in.Input) > 0 && in.Input[0] == '"' {
		req.Messages = append(req.Messages, requestMessage{Role: "user", Content: in.Input})
	} else {
		var items []responseInput
		if json.Unmarshal(in.Input, &items) != nil || len(items) == 0 {
			return req, errors.New("input must be a string or a non-empty array of items")
		}
		for i, item := range items {
			if item.Type == "additional_tools" {
				in.Tools = append(in.Tools, item.Tools...)
				continue
			}
			if err := req.addResponseItem(item); err != nil {
				return req, fmt.Errorf("input[%d]: %w", i, err)
			}
		}
	}
	for _, t := range in.Tools {
		if t.Type != "function" {
			return req, errors.New("only client-provided function tools are supported")
		}
		req.Tools = append(req.Tools, tool{Type: t.Type, Function: t.functionDefinition})
	}
	if len(in.ToolChoice) > 0 && in.ToolChoice[0] == '{' {
		var choice struct {
			Type string `json:"type"`
			Name string `json:"name"`
		}
		if json.Unmarshal(in.ToolChoice, &choice) != nil || choice.Type != "function" || !functionName.MatchString(choice.Name) {
			return req, errors.New("expected a named function in tool_choice")
		}
		req.ToolChoice, _ = json.Marshal(object{"type": "function", "function": object{"name": choice.Name}})
	}
	return req, nil
}

func (req *chatRequest) addResponseItem(item responseInput) error {
	var msg requestMessage
	var err error
	switch item.Type {
	case "", "message": // pi omits type on developer and user messages
		switch item.Role {
		case "user", "assistant", "developer", "system":
			msg.Role = item.Role
		default:
			return errors.New("invalid message role")
		}
		msg.Content, err = responseContent(item.Content)
	case "reasoning":
		// Opaque reasoning from earlier turns is not a user instruction.
		return nil
	case "function_call":
		call := toolCall{ID: item.CallID, Type: "function", Function: acp.Call{Name: item.Name, Arguments: item.Arguments}}
		// Consecutive calls share one assistant message. The common prompt
		// validator enforces unique IDs and one matching output per call.
		if n := len(req.Messages); n > 0 && req.Messages[n-1].Role == "assistant" {
			last := &req.Messages[n-1]
			last.ToolCalls = append(last.ToolCalls, call)
			return nil
		}
		msg = requestMessage{Role: "assistant", ToolCalls: []toolCall{call}}
	case "function_call_output":
		msg = requestMessage{Role: "tool", ToolCallID: item.CallID, toolOutput: true}
		msg.Content, err = responseContent(item.Output)
	default:
		return errors.New("unsupported Responses input item type")
	}
	if err != nil {
		return err
	}
	req.Messages = append(req.Messages, msg)
	return nil
}

// Convert typed parts, keeping image validation, network policy and byte
// limits in chatRequest.prompt/imageBlock rather than downloading here.
func responseContent(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) > 0 && raw[0] == '"' {
		return raw, nil
	}
	var parts []struct {
		Type     string  `json:"type"`
		Text     *string `json:"text"`
		Refusal  *string `json:"refusal"`
		ImageURL string  `json:"image_url"`
	}
	if json.Unmarshal(raw, &parts) != nil || len(parts) == 0 {
		return nil, errors.New("expected a string or a non-empty content array")
	}
	out := make([]object, 0, len(parts))
	for _, p := range parts {
		switch p.Type {
		case "text", "input_text", "output_text":
			if p.Text == nil {
				return nil, errors.New("text content requires text")
			}
			out = append(out, object{"type": "text", "text": *p.Text})
		case "refusal":
			if p.Refusal == nil {
				return nil, errors.New("missing refusal text")
			}
			out = append(out, object{"type": "text", "text": *p.Refusal})
		case "input_image":
			if p.ImageURL == "" {
				return nil, errors.New("input_image requires image_url")
			}
			out = append(out, object{"type": "image_url", "image_url": object{"url": p.ImageURL}})
		default:
			return nil, errors.New("unsupported Responses content type")
		}
	}
	return json.Marshal(out)
}
