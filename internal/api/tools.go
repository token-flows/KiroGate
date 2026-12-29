package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"

	"kiroacp/internal/acp"
)

var functionName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

type functionDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
	Strict      bool            `json:"strict"`
}

type tool struct {
	Type     string             `json:"type"`
	Function functionDefinition `json:"function"`
}

type toolCall struct {
	ID       string   `json:"id"`
	Type     string   `json:"type"`
	Function acp.Call `json:"function"`
}

// Normalize the original Chat Completions function API into the tools API.
// Legacy results identify their call by name rather than by a tool_call_id.
func (req *chatRequest) normalizeFunctions() error {
	if len(req.Functions) > 0 || req.FunctionCall != nil {
		if len(req.Tools) > 0 || (len(req.ToolChoice) > 0 && string(req.ToolChoice) != "null") {
			return errors.New("cannot mix legacy functions with tools")
		}
		for _, fn := range req.Functions {
			req.Tools = append(req.Tools, tool{Type: "function", Function: fn})
		}
		if req.FunctionCall != nil {
			raw := *req.FunctionCall
			if len(raw) > 0 && raw[0] == '{' {
				var named struct {
					Name string `json:"name"`
				}
				if json.Unmarshal(raw, &named) != nil || !functionName.MatchString(named.Name) {
					return errors.New("invalid function_call name")
				}
				req.ToolChoice, _ = json.Marshal(object{"type": "function", "function": named})
			} else if string(raw) == `"auto"` || string(raw) == `"none"` {
				req.ToolChoice = raw
			} else {
				return errors.New("invalid function_call")
			}
		}
	}
	for i := range req.Messages {
		m := &req.Messages[i]
		if m.FunctionCall != nil {
			if m.Role != "assistant" || len(m.ToolCalls) != 0 {
				return errors.New("unexpected function_call")
			}
			m.ToolCalls = []toolCall{{ID: fmt.Sprintf("legacy_%d", i), Type: "function", Function: *m.FunctionCall}}
		}
		if m.Role == "function" {
			if i == 0 || req.Messages[i-1].FunctionCall == nil || req.Messages[i-1].FunctionCall.Name != m.Name {
				return errors.New("unmatched function result")
			}
			m.Role = "tool"
			m.ToolCallID = req.Messages[i-1].ToolCalls[0].ID
		}
	}
	return nil
}

func (req *chatRequest) functions(turn *acp.Request) error {
	if err := req.normalizeFunctions(); err != nil {
		return err
	}
	if len(req.Tools) > 128 {
		return errors.New("at most 128 functions are supported")
	}
	choice, selected := "auto", ""
	if len(req.ToolChoice) > 0 && string(req.ToolChoice) != "null" {
		if json.Unmarshal(req.ToolChoice, &choice) != nil {
			var named tool
			if json.Unmarshal(req.ToolChoice, &named) != nil || named.Type != "function" || named.Function.Name == "" {
				return errors.New("invalid tool_choice")
			}
			choice, selected = "required", named.Function.Name
		}
	}
	switch choice {
	case "none":
		return nil
	case "auto":
	case "required":
		turn.RequireTool = true
	default:
		return errors.New("tool_choice must be auto, none, required or a named function")
	}
	seen := map[string]bool{}
	for _, t := range req.Tools {
		f := t.Function
		if t.Type != "function" || !functionName.MatchString(f.Name) || seen[f.Name] {
			return errors.New("expected uniquely named function tools")
		}
		seen[f.Name] = true
		if selected != "" && f.Name != selected {
			continue
		}
		if f.Strict {
			return errors.New("ACP does not guarantee strict function schemas")
		}
		if len(f.Parameters) == 0 {
			f.Parameters = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		var schema struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(f.Parameters, &schema) != nil || schema.Type != "object" {
			return errors.New("function parameters must be an object JSON Schema")
		}
		turn.Functions = append(turn.Functions, acp.Function{Name: f.Name, Description: f.Description, Parameters: f.Parameters})
	}
	if turn.RequireTool && len(turn.Functions) == 0 {
		return errors.New("tool_choice requires a matching function")
	}
	return nil
}

func validateCalls(calls []toolCall, pending map[string]bool) error {
	for _, call := range calls {
		var args map[string]json.RawMessage
		if call.ID == "" || pending[call.ID] || call.Type != "function" || !functionName.MatchString(call.Function.Name) || json.Unmarshal([]byte(call.Function.Arguments), &args) != nil || args == nil {
			return errors.New("invalid assistant tool_calls")
		}
		pending[call.ID] = true
	}
	return nil
}
