package acp

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestImageAndConfig(t *testing.T) {
	client, ctx := testClient(t)
	req := textRequest("other", "__image__")
	req.Prompt = append(req.Prompt, Block{Type: "image", MimeType: "image/png", Data: "aW1hZ2U="})
	req.Effort = "high"
	req.Sampling = map[string]float64{"temperature": 0.5, "top_p": 0.8, "max_tokens": 500}
	var ignored []string
	req.OnIgnored = func(list []string) { ignored = list }
	result, err := client.Chat(ctx, req, nil)
	if err != nil || result.StopReason != "end_turn" || !slices.Equal(ignored, []string{"top_p", "max_tokens"}) || result.Credits == nil || *result.Credits != 0.75 || result.Tokens != nil {
		t.Fatalf("image/config: %+v %v", result, err)
	}
	req.Effort = "invalid"
	if _, err = client.Chat(ctx, req, nil); !errors.Is(err, ErrEffort) {
		t.Fatalf("effort: %v", err)
	}
	t.Setenv("KIRO_TEST_NO_IMAGES", "true")
	if _, err = client.Chat(ctx, req, nil); !errors.Is(err, ErrImages) {
		t.Fatalf("unsupported images: %v", err)
	}
}

func TestMCPFunction(t *testing.T) {
	client, ctx := testClient(t)
	req := textRequest(DefaultModel, "weather")
	req.Functions = []Function{{Name: "weather", Parameters: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}}}`)}}
	req.RequireTool = true
	result, err := client.Chat(ctx, req, func(string) error { return errors.New("unexpected text") })
	if err != nil || result.StopReason != "tool_calls" || result.Call == nil || result.Call.Name != "weather" || result.Call.Arguments != `{"city":"Paris"}` {
		t.Fatalf("call: %+v %v", result, err)
	}
}

func TestIdentityAndUsage(t *testing.T) {
	b := bridge{name: "mine", functions: []Function{{Name: "weather"}}}
	const permission = `{"sessionId":"s1","toolCall":{"toolCallId":"a","title":"weather","rawInput":{"city":"Paris"}},"_meta":{"kiro":{"mcpTool":{"version":1,"identity":{"serverName":"mine","toolName":"weather"}}}}}`
	for _, bad := range []string{strings.Replace(permission, "s1", "s2", 1), strings.Replace(permission, "mine", "foreign", 1), strings.ReplaceAll(permission, "weather", "shell"), strings.Replace(permission, `"version":1`, `"version":2`, 1)} {
		if b.permission("s1", json.RawMessage(bad)) != nil {
			t.Fatal("untrusted permission turned into a call")
		}
	}
	if b.permission("s1", json.RawMessage(permission)) == nil {
		t.Fatal("expected a valid permission")
	}
	var result Result
	result.metering(json.RawMessage(`{"kind":"context_usage","usagePercentage":2.5,"tokenUsage":{"inputTokens":10,"outputTokens":5}}`))
	for range 2 {
		result.metering(json.RawMessage(`{"kind":"turn_completion","promptTurnSummaries":[{"unit":"credit","usage":0.25},{"unit":"credit","usage":0.5}]}`))
	}
	if result.Tokens != nil || result.Credits == nil || *result.Credits != 0.75 {
		t.Fatalf("unexpected usage: %+v", result)
	}
	result.metering(json.RawMessage(`{"kind":"turn_completion","tokenUsage":{"inputTokens":10,"outputTokens":5}}`))
	if result.Tokens == nil || *result.Tokens != (Tokens{10, 5, 15}) {
		t.Fatalf("explicit tokens: %+v", result)
	}
	result.readTokens(json.RawMessage(`{"inputTokens":null,"outputTokens":4}`))
	if result.Tokens.Total != 15 {
		t.Fatal("incomplete update replaced token counts")
	}
}
