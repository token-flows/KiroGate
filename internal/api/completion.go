package api

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"kiroacp/internal/acp"
)

var errStop = errors.New("client stop sequence matched")

// Both wire formats share the same ACP execution and settlement path.
type turnWriter interface {
	emit(string) error
	report(*acp.Result, charge, bool)
	finish(string, acp.Result)
	streamError(object) bool
}

type completion struct {
	writer          http.ResponseWriter
	id              string
	created         int64
	model           string
	stream          bool
	includeUsage    bool
	usageMeta       object
	legacyFunctions bool
	started         bool
	text            strings.Builder
	stops           []string
	pending         string
}

func newCompletion(w http.ResponseWriter, req chatRequest, stops []string) *completion {
	var id [16]byte
	_, _ = rand.Read(id[:])
	return &completion{writer: w, id: fmt.Sprintf("chatcmpl-%x", id), created: time.Now().Unix(),
		model: req.Model, stream: req.Stream, stops: stops, includeUsage: req.StreamOptions.IncludeUsage,
		legacyFunctions: len(req.Functions) > 0}
}

func (c *completion) response(kind string, choice object) object {
	choice["index"] = 0
	return object{"id": c.id, "object": kind, "created": c.created, "model": c.model, "choices": []object{choice}}
}

func (c *completion) event(data any) error {
	return c.sendEvent("", data)
}

func (c *completion) sendEvent(name string, data any) error {
	b, err := json.Marshal(data)
	if err != nil {
		return err
	}
	if name != "" {
		name = "event: " + name + "\n"
	}
	if _, err := fmt.Fprintf(c.writer, "%sdata: %s\n\n", name, b); err != nil {
		return err
	}
	return http.NewResponseController(c.writer).Flush()
}

func (c *completion) chunk(delta object, reason any) error {
	data := c.response("chat.completion.chunk", object{"delta": delta, "finish_reason": reason})
	if c.includeUsage {
		data["usage"] = nil
	}
	return c.event(data)
}

func (c *completion) startStream() {
	c.started = true
	c.writer.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	c.writer.Header().Set("Cache-Control", "no-cache, no-transform")
	c.writer.Header().Set("X-Accel-Buffering", "no")
}

func (c *completion) start() error {
	if c.started {
		return nil
	}
	c.startStream()
	return c.chunk(object{"role": "assistant", "content": ""}, nil)
}

func (c *completion) streamError(body object) bool {
	if !c.started {
		return false
	}
	if c.event(body) == nil {
		fmt.Fprint(c.writer, "data: [DONE]\n\n")
	}
	return true
}

// Buffered Chat Completions and the final Responses snapshot both need the
// accumulated text. Bound it even when the Responses deltas are streamed.
func (c *completion) appendText(text string) error {
	if c.text.Len()+len(text) > 16<<20 {
		return errors.New("Kiro response exceeds limit")
	}
	c.text.WriteString(text)
	return nil
}

func (c *completion) write(text string) error {
	if text == "" {
		return nil
	}
	if !c.stream {
		return c.appendText(text)
	}
	if err := c.start(); err != nil {
		return err
	}
	return c.chunk(object{"content": text}, nil)
}

// Keep only a possible prefix of a stop sequence between ACP chunks, so that a
// split stop is never exposed to an SSE consumer (including Unicode text).
func (c *completion) emit(text string) error {
	if len(c.stops) == 0 {
		return c.write(text)
	}
	text = c.pending + text
	cut, keep := len(text), 0
	for _, stop := range c.stops {
		if i := strings.Index(text, stop); i >= 0 {
			cut = min(cut, i)
		}
		for n := min(len(text), len(stop)-1); n > keep; n-- {
			if strings.HasSuffix(text, stop[:n]) {
				keep = n
				break
			}
		}
	}
	if cut < len(text) {
		c.pending = ""
		if err := c.write(text[:cut]); err != nil {
			return err
		}
		return errStop
	}
	c.pending = text[len(text)-keep:]
	return c.write(text[:len(text)-keep])
}

// Estimates are opt-in on /v1 and are never presented as measured credits.
// Keep the standard usage shape intact for OpenAI-compatible relays.
func (c *completion) report(result *acp.Result, row charge, admin bool) {
	if result.Tokens == nil {
		result.Tokens = &acp.Tokens{Prompt: row.InputTokens, Completion: row.OutputTokens, Total: addCount(row.InputTokens, row.OutputTokens)}
	}
	if row.EstimatedCache != 0 {
		tokens := *result.Tokens
		tokens.Details = &acp.PromptDetails{Cached: row.CachedTokens}
		result.Tokens = &tokens
	}
	source := row.CacheSource
	if source == "" {
		source = "unknown"
	}
	c.usageMeta = object{"tokens_estimated": row.EstimatedTokens != 0, "cache_estimated": row.EstimatedCache != 0, "cache_source": source}
	if admin {
		mode := "new"
		if result.Warm {
			mode = "warm"
		} else if result.Reused {
			mode = "restored"
		}
		c.usageMeta["session_mode"] = mode
		c.usageMeta["session_ref"] = row.SessionRef
		c.usageMeta["session_turn"] = row.SessionTurn
		c.usageMeta["delta_input_tokens"] = row.DeltaInputTokens
	}
}

func (c *completion) addMetering(data object, result acp.Result) {
	if c.usageMeta != nil {
		data["kiro_usage"] = c.usageMeta
	}
	if result.Tokens != nil {
		data["usage"] = result.Tokens
	}
	if result.Credits != nil {
		data["kiro_credits"] = *result.Credits
	}
}

func (c *completion) finish(reason string, result acp.Result) {
	if err := c.write(c.pending); err != nil {
		if !c.started {
			writeJSON(c.writer, 502, apiError("server_error", "kiro_error", "Kiro response exceeds limit."))
		}
		return
	}
	msg := object{}
	if result.Call != nil {
		if c.legacyFunctions {
			reason = "function_call"
			msg["function_call"] = result.Call
		} else {
			tool := object{"id": "call_" + strings.TrimPrefix(c.id, "chatcmpl-"), "type": "function", "function": result.Call}
			if c.stream {
				tool["index"] = 0
			}
			msg["tool_calls"] = []object{tool}
		}
	}
	if !c.stream {
		msg["role"] = "assistant"
		msg["content"] = c.text.String()
		if result.Call != nil && c.text.Len() == 0 {
			msg["content"] = nil
		}
		data := c.response("chat.completion", object{"message": msg, "finish_reason": reason})
		c.addMetering(data, result)
		writeJSON(c.writer, http.StatusOK, data)
		return
	}
	if c.start() != nil {
		return
	}
	if result.Call != nil && c.chunk(msg, nil) != nil {
		return
	}
	if c.chunk(object{}, reason) != nil {
		return
	}
	if c.includeUsage && (result.Tokens != nil || result.Credits != nil) {
		data := object{"id": c.id, "object": "chat.completion.chunk", "created": c.created, "model": c.model, "choices": []object{}, "usage": nil}
		c.addMetering(data, result)
		if c.event(data) != nil {
			return
		}
	}
	fmt.Fprint(c.writer, "data: [DONE]\n\n")
}
