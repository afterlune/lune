package anthropic

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/internal/host/model"
)

func TestRuntimeContextUpdatesStayInHistoryOnBothProtocols(t *testing.T) {
	first := model.ModelRequest{Instructions: "fixed rules", Input: model.NewResponseInputItems(
		model.InputMessage{Role: model.RoleDeveloper, Content: model.NewMessageText("[Runtime context]\nPlan mode")},
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("plan this")},
	)}
	next := first
	next.Input = model.NewResponseInputItems(append(append([]model.InputItem(nil), first.Input.Items...),
		model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText("plan ready")},
		model.InputMessage{Role: model.RoleDeveloper, Content: model.NewMessageText("[Runtime context]\nImplementation mode")},
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("implement")},
	)...)
	before, err := toAnthropicRequest(first, model.ModelProfile{Model: "test", MaxOutputTokens: 100}, false)
	if err != nil {
		t.Fatal(err)
	}
	after, err := toAnthropicRequest(next, model.ModelProfile{Model: "test", MaxOutputTokens: 100}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before.System, after.System) {
		t.Fatal("context update rewrote Anthropic system")
	}
	if !reflect.DeepEqual(before.Messages, after.Messages[:len(before.Messages)]) {
		t.Fatal("context update rewrote Anthropic message prefix")
	}
	var wire struct {
		Instructions string
		Input        model.ResponseInput
	}
	encoded, err := json.Marshal(model.ModelRequest(next))
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(encoded, &wire); err != nil {
		t.Fatal(err)
	}
	if wire.Instructions != first.Instructions || len(wire.Input.Items) != 5 {
		t.Fatal("Responses lost fixed instructions or history updates")
	}
}

func TestAnthropicMessagesRejectsUnsupportedModalitiesExplicitly(t *testing.T) {
	request := model.ResponseRequest{Input: model.NewResponseInputItems(model.InputMessage{
		Role:    model.RoleUser,
		Content: model.NewMessageContentParts(model.UnknownContentPart{Raw: json.RawMessage(`{"type":"input_audio","data":"opaque"}`)}),
	})}
	_, err := toAnthropicRequest(request, model.ModelProfile{Model: "claude-test", MaxOutputTokens: 100}, false)
	if err == nil || !strings.Contains(err.Error(), "cannot map content part") {
		t.Fatalf("unsupported modality error = %v", err)
	}
}

func TestAnthropicPromptCacheBreakpointMarksLastSharedInputItem(t *testing.T) {
	request := model.ModelRequest{
		Instructions: "stable instructions",
		Input: model.NewResponseInputItems(
			model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("shared one")},
			model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("shared two")},
			model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("branch task")},
		),
		PromptCache: &model.PromptCacheHint{Key: "provider-agnostic-key", PrefixItems: 2},
	}
	wire, err := toAnthropicRequest(request, model.ModelProfile{Model: "claude-test", MaxOutputTokens: 100}, false)
	if err != nil {
		t.Fatalf("toAnthropicRequest: %v", err)
	}
	if len(wire.Messages) != 1 || len(wire.Messages[0].Content) != 3 {
		t.Fatalf("Anthropic messages = %#v, want one merged message with three blocks", wire.Messages)
	}
	if wire.Messages[0].Content[0]["cache_control"] != nil {
		t.Fatalf("cache breakpoint was placed before the shared prefix ended: %#v", wire.Messages[0].Content[0])
	}
	if control, ok := wire.Messages[0].Content[1]["cache_control"].(map[string]string); !ok || control["type"] != "ephemeral" {
		t.Fatalf("cache breakpoint = %#v, want ephemeral on the last common block", wire.Messages[0].Content[1]["cache_control"])
	}
	if wire.Messages[0].Content[2]["cache_control"] != nil {
		t.Fatalf("branch-specific task block was cached: %#v", wire.Messages[0].Content[2])
	}
}

func TestAnthropicImageDecodesCaseInsensitiveEscapedDataURL(t *testing.T) {
	image, err := anthropicImage(model.InputImage{ImageURL: "DATA:IMAGE/PNG;BASE64,%2B%2F8%3D"})
	if err != nil {
		t.Fatalf("anthropicImage: %v", err)
	}
	source, ok := image["source"].(map[string]any)
	if !ok {
		t.Fatalf("image source = %#v, want object", image["source"])
	}
	if source["media_type"] != "image/png" || source["data"] != "+/8=" {
		t.Fatalf("image source = %#v, want normalized image/png base64 payload", source)
	}
}

func TestUnauthenticatedRequestOmitsAPIKey(t *testing.T) {
	if _, present := anthropicHeaders("", "application/json")["x-api-key"]; present {
		t.Fatal("sent an empty API key")
	}
}

func TestReadAnthropicStreamCapturesTopLevelMessageDeltaUsage(t *testing.T) {
	sse := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_123","model":"claude-sonnet-4","usage":{"input_tokens":100,"cache_read_input_tokens":40,"cache_creation_input_tokens":10}}}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}`,
		"",
		"event: content_block_stop",
		`data: {"type":"content_block_stop","index":0}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":73}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
	}, "\n")

	response, err := readAnthropicStream(context.Background(), strings.NewReader(sse), nil, "fallback-model", "anthropic")
	if err != nil {
		t.Fatalf("readAnthropicStream: %v", err)
	}
	if response.Usage.InputTokens != 150 {
		t.Fatalf("InputTokens = %d, want 150", response.Usage.InputTokens)
	}
	if response.Usage.OutputTokens != 73 {
		t.Fatalf("OutputTokens = %d, want 73", response.Usage.OutputTokens)
	}
	if response.Usage.TotalTokens != 223 {
		t.Fatalf("TotalTokens = %d, want 223", response.Usage.TotalTokens)
	}
	if response.Usage.InputTokensDetails.CachedTokens != 40 || response.Usage.InputTokensDetails.CacheCreationTokens != 10 {
		t.Fatalf("InputTokensDetails = %+v, want cached=40 creation=10", response.Usage.InputTokensDetails)
	}
}

func TestToolCompletionAfterBlockStop(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"type":"message_start","message":{"id":"m","model":"demo"}}`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"c","name":"read_file","input":{}}}`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"path\":"}}`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"\"a\"}"}}`,
		`data: {"type":"content_block_stop","index":0}`,
		`data: {"type":"message_stop"}`, ""}, "\n\n")
	count := 0
	_, err := readAnthropicStream(t.Context(), strings.NewReader(sse), func(e model.ModelStreamEvent) error {
		if e.Type == model.ModelStreamToolCompleted {
			count++
			if e.ToolCall == nil || e.ToolCall.Arguments != `{"path":"a"}` || e.ToolCall.CallID != "c" {
				t.Fatalf("%+v", e)
			}
		}
		return nil
	}, "demo", "test")
	if err != nil || count != 1 {
		t.Fatalf("err=%v completed=%d", err, count)
	}
}
