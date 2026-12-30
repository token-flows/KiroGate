package api

import (
	"net/http"
	"strings"
	"time"

	"kiroacp/internal/acp"
)

// A Responses stream is a sequence of named events, not Chat Completions
// chunks. The terminal snapshot uses the same items and IDs as the deltas.
type responseWriter struct {
	*completion
	metadata   map[string]string
	maxOutput  *int
	sequence   int
	messageID  string
	callID     string
	functionID string
}

func newResponseWriter(c *completion, req *responsesRequest) *responseWriter {
	suffix := strings.TrimPrefix(c.id, "chatcmpl-")
	c.id = "resp_" + suffix
	return &responseWriter{
		completion: c, metadata: req.Metadata, maxOutput: req.MaxOutputTokens,
		messageID: "msg_" + suffix, callID: "call_" + suffix, functionID: "fc_" + suffix,
	}
}

func (rw *responseWriter) snapshot(status string, output []object) object {
	// Do not mirror private instructions, the input transcript or tool schemas
	// into SSE frames. A relay may have inserted its own instructions.
	return object{
		"id": rw.id, "object": "response", "created_at": rw.created, "model": rw.model,
		"status": status, "error": nil, "incomplete_details": nil, "output": output, "usage": nil,
		"store": false, "parallel_tool_calls": false, "metadata": rw.metadata,
		"max_output_tokens": rw.maxOutput, "previous_response_id": nil,
	}
}

func (rw *responseWriter) send(kind string, fields object) error {
	fields["type"] = kind
	fields["sequence_number"] = rw.sequence
	rw.sequence++
	return rw.sendEvent(kind, fields)
}

// Delay headers until the first delta or a successful tool-only/empty result.
// This preserves the normal HTTP status for validation and upstream failures.
func (rw *responseWriter) begin() error {
	if rw.started {
		return nil
	}
	rw.startStream()
	initial := rw.snapshot("in_progress", []object{})
	if err := rw.send("response.created", object{"response": initial}); err != nil {
		return err
	}
	return rw.send("response.in_progress", object{"response": initial})
}

func outputText(text string) object {
	return object{"type": "output_text", "text": text, "annotations": []object{}, "logprobs": []object{}}
}

func (rw *responseWriter) message(status string, parts ...object) object {
	if parts == nil {
		parts = []object{}
	}
	return object{"type": "message", "id": rw.messageID, "role": "assistant", "status": status, "content": parts}
}

func (rw *responseWriter) textEvent(kind string, fields object) error {
	fields["item_id"], fields["output_index"], fields["content_index"] = rw.messageID, 0, 0
	return rw.send(kind, fields)
}

func (rw *responseWriter) beginText() error {
	if err := rw.send("response.output_item.added", object{"output_index": 0, "item": rw.message("in_progress")}); err != nil {
		return err
	}
	return rw.textEvent("response.content_part.added", object{"part": outputText("")})
}

func (rw *responseWriter) emit(text string) error {
	if text == "" {
		return nil
	}
	first := rw.text.Len() == 0
	if err := rw.appendText(text); err != nil {
		return err
	}
	if !rw.stream {
		return nil
	}
	if first {
		if err := rw.begin(); err != nil {
			return err
		}
		if err := rw.beginText(); err != nil {
			return err
		}
	}
	return rw.textEvent("response.output_text.delta", object{"delta": text, "logprobs": []object{}})
}

func (rw *responseWriter) endText(status string) (object, error) {
	part := outputText(rw.text.String())
	item := rw.message(status, part)
	if !rw.stream {
		return item, nil
	}
	if rw.text.Len() == 0 {
		if err := rw.beginText(); err != nil {
			return nil, err
		}
	}
	if err := rw.textEvent("response.output_text.done", object{"text": rw.text.String(), "logprobs": []object{}}); err != nil {
		return nil, err
	}
	if err := rw.textEvent("response.content_part.done", object{"part": part}); err != nil {
		return nil, err
	}
	return item, rw.send("response.output_item.done", object{"output_index": 0, "item": item})
}

// ACP hands back validated arguments as one complete JSON string at the
// permission boundary. Send one delta; never run the function in the gateway.
func (rw *responseWriter) function(index int, call *acp.Call) (object, error) {
	item := object{"type": "function_call", "id": rw.functionID, "call_id": rw.callID, "name": call.Name, "arguments": "", "status": "in_progress"}
	if rw.stream {
		if err := rw.send("response.output_item.added", object{"output_index": index, "item": item}); err != nil {
			return nil, err
		}
		if err := rw.send("response.function_call_arguments.delta", object{"output_index": index, "item_id": rw.functionID, "delta": call.Arguments}); err != nil {
			return nil, err
		}
		if err := rw.send("response.function_call_arguments.done", object{"output_index": index, "item_id": rw.functionID, "name": call.Name, "arguments": call.Arguments}); err != nil {
			return nil, err
		}
	}
	item["arguments"], item["status"] = call.Arguments, "completed"
	if rw.stream {
		if err := rw.send("response.output_item.done", object{"output_index": index, "item": item}); err != nil {
			return nil, err
		}
	}
	return item, nil
}

func (rw *responseWriter) finish(reason string, result acp.Result) {
	if rw.stream && rw.begin() != nil {
		return
	}
	status := "completed"
	var incomplete object
	switch reason {
	case "length":
		status, incomplete = "incomplete", object{"reason": "max_output_tokens"}
	case "content_filter":
		status, incomplete = "incomplete", object{"reason": "content_filter"}
	}
	output := make([]object, 0, 2)
	if rw.text.Len() > 0 || result.Call == nil {
		item, err := rw.endText(status)
		if err != nil {
			return
		}
		output = append(output, item)
	}
	if result.Call != nil {
		item, err := rw.function(len(output), result.Call)
		if err != nil {
			return
		}
		output = append(output, item)
	}
	data := rw.snapshot(status, output)
	data["incomplete_details"] = incomplete
	if status == "completed" {
		data["completed_at"] = time.Now().Unix()
	}
	rw.addMetering(data, result)
	if t := result.Tokens; t != nil {
		u := object{"input_tokens": t.Prompt, "output_tokens": t.Completion, "total_tokens": t.Total}
		if t.Details != nil {
			u["input_tokens_details"] = t.Details
		}
		data["usage"] = u
	}
	if rw.stream {
		_ = rw.send("response."+status, object{"response": data})
		return
	}
	writeJSON(rw.writer, http.StatusOK, data)
}

func (rw *responseWriter) streamError(body object) bool {
	if !rw.started {
		return false
	}
	output := []object{}
	if rw.text.Len() > 0 {
		output = append(output, rw.message("incomplete", outputText(rw.text.String())))
	}
	data := rw.snapshot("failed", output)
	data["error"] = body["error"]
	_ = rw.send("response.failed", object{"response": data})
	return true
}
