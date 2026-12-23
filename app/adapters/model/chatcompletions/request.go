package chatcompletions

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/afterlune/lune/app/internal/host/model"
	wire "github.com/afterlune/lune/app/internal/host/model/transport"
)

type chatRequest struct {
	Model          string           `json:"model"`
	Messages       []chatMessage    `json:"messages"`
	Tools          []map[string]any `json:"tools,omitempty"`
	ToolChoice     any              `json:"tool_choice,omitempty"`
	ResponseFormat map[string]any   `json:"response_format,omitempty"`
	MaxTokens      *int64           `json:"max_tokens,omitempty"`
	Temperature    *float64         `json:"temperature,omitempty"`
	TopP           *float64         `json:"top_p,omitempty"`
	Stream         bool             `json:"stream,omitempty"`
	StreamOptions  map[string]any   `json:"stream_options,omitempty"`
}

type chatMessage struct {
	Role       string         `json:"role"`
	Content    any            `json:"content,omitempty"`
	ToolCalls  []chatToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
}

type chatToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function chatFunctionCall `json:"function"`
}

type chatFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

func toChatRequest(request model.ModelRequest, profile model.ModelProfile, stream bool) (chatRequest, error) {
	modelID := wire.ModelID(request.Model, profile)
	if strings.TrimSpace(modelID) == "" {
		return chatRequest{}, errors.New("Chat Completions request requires a model ID")
	}
	payload := chatRequest{
		Model:       modelID,
		Temperature: request.Temperature,
		TopP:        request.TopP,
		Stream:      stream,
	}
	if request.MaxOutputTokens != nil {
		payload.MaxTokens = request.MaxOutputTokens
	} else if profile.MaxOutputTokens > 0 {
		maxTokens := profile.MaxOutputTokens
		payload.MaxTokens = &maxTokens
	}
	if stream {
		payload.StreamOptions = map[string]any{"include_usage": true}
	}
	if strings.TrimSpace(request.Instructions) != "" {
		payload.Messages = append(payload.Messages, chatMessage{Role: "system", Content: request.Instructions})
	}
	var pendingToolMedia []map[string]any
	flushToolMedia := func() {
		if len(pendingToolMedia) == 0 {
			return
		}
		payload.Messages = append(payload.Messages, chatMessage{Role: "user", Content: pendingToolMedia})
		pendingToolMedia = nil
	}
	if request.Input != nil {
		if request.Input.Text != nil {
			payload.Messages = append(payload.Messages, chatMessage{Role: "user", Content: *request.Input.Text})
		} else {
			for _, item := range request.Input.Items {
				if err := appendChatInput(&payload.Messages, &pendingToolMedia, flushToolMedia, item); err != nil {
					return chatRequest{}, err
				}
			}
			flushToolMedia()
		}
	}
	if len(payload.Messages) == 0 {
		return chatRequest{}, errors.New("Chat Completions requires instructions or at least one message")
	}
	for _, definition := range request.Tools {
		function, ok := definition.(model.FunctionTool)
		if !ok {
			return chatRequest{}, fmt.Errorf("Chat Completions does not support tool definition %T", definition)
		}
		schema := json.RawMessage(function.Parameters)
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		fn := map[string]any{
			"name":       function.Name,
			"parameters": schema,
		}
		if function.Description != "" {
			fn["description"] = function.Description
		}
		if function.Strict != nil {
			fn["strict"] = *function.Strict
		}
		payload.Tools = append(payload.Tools, map[string]any{"type": "function", "function": fn})
	}
	if request.ToolChoice != nil {
		choice, err := chatToolChoice(*request.ToolChoice)
		if err != nil {
			return chatRequest{}, err
		}
		payload.ToolChoice = choice
	}
	if request.Text != nil {
		format, err := chatResponseFormat(request.Text.Format)
		if err != nil {
			return chatRequest{}, err
		}
		payload.ResponseFormat = format
	}
	return payload, nil
}

func appendChatInput(messages *[]chatMessage, pendingToolMedia *[]map[string]any, flushToolMedia func(), item model.InputItem) error {
	switch value := item.(type) {
	case model.ProviderContext, *model.ProviderContext, model.InputReasoning, *model.InputReasoning, model.InputAdditionalTools, *model.InputAdditionalTools:
		return nil
	case model.InputMessage:
		flushToolMedia()
		role := wire.InlineRole(value)
		mappedRole := ""
		switch role {
		case model.RoleSystem, model.RoleDeveloper:
			mappedRole = "system"
		case model.RoleUser:
			mappedRole = "user"
		case model.RoleAssistant:
			mappedRole = "assistant"
		default:
			return fmt.Errorf("unsupported Chat Completions message role %q", role)
		}
		content, err := chatMessageContent(value.Content)
		if err != nil {
			return err
		}
		*messages = append(*messages, chatMessage{Role: mappedRole, Content: content})
	case *model.InputMessage:
		if value == nil {
			return nil
		}
		return appendChatInput(messages, pendingToolMedia, flushToolMedia, *value)
	case model.InputFunctionCall:
		flushToolMedia()
		args := value.Arguments
		if strings.TrimSpace(args) == "" {
			args = "{}"
		}
		call := chatToolCall{
			ID:       value.CallID,
			Type:     "function",
			Function: chatFunctionCall{Name: value.Name, Arguments: args},
		}
		if n := len(*messages); n > 0 && (*messages)[n-1].Role == "assistant" {
			(*messages)[n-1].ToolCalls = append((*messages)[n-1].ToolCalls, call)
			return nil
		}
		*messages = append(*messages, chatMessage{Role: "assistant", ToolCalls: []chatToolCall{call}})
	case model.InputFunctionCallOutput:
		text, media, err := chatToolOutputContent(value.Output)
		if err != nil {
			return err
		}
		*messages = append(*messages, chatMessage{Role: "tool", ToolCallID: value.CallID, Content: text})
		for _, part := range media {
			if part["type"] == "input_audio" {
				*pendingToolMedia = append(*pendingToolMedia, map[string]any{"type": "text", "text": fmt.Sprintf("Audio from tool call %q:", value.CallID)})
			}
			*pendingToolMedia = append(*pendingToolMedia, part)
		}
	case model.UnknownInputItem:
		decoded, err := wire.DecodeInputItem(value.Raw)
		if err == nil {
			if _, stillUnknown := decoded.(model.UnknownInputItem); !stillUnknown {
				return appendChatInput(messages, pendingToolMedia, flushToolMedia, decoded)
			}
		}
		var header struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(value.Raw, &header) == nil && (header.Type == "reasoning" || header.Type == "compaction") {
			return nil
		}
		return fmt.Errorf("Chat Completions cannot map input item %q", header.Type)
	default:
		return fmt.Errorf("Chat Completions does not support input item %T", item)
	}
	return nil
}

func chatMessageContent(content model.MessageContent) (any, error) {
	if content.Text != nil {
		return *content.Text, nil
	}
	parts := make([]map[string]any, 0, len(content.Parts))
	for _, part := range content.Parts {
		mapped, err := chatContentPart(part)
		if err != nil {
			return nil, err
		}
		parts = append(parts, mapped)
	}
	if len(parts) == 1 && parts[0]["type"] == "text" {
		return parts[0]["text"], nil
	}
	if len(parts) == 0 {
		return "", nil
	}
	return parts, nil
}

func chatContentPart(part model.ContentPart) (map[string]any, error) {
	switch value := part.(type) {
	case model.InputText:
		return map[string]any{"type": "text", "text": value.Text}, nil
	case model.OutputText:
		return map[string]any{"type": "text", "text": value.Text}, nil
	case model.ReasoningText:
		return map[string]any{"type": "text", "text": value.Text}, nil
	case model.InputImage:
		if value.ImageURL == "" {
			return nil, errors.New("Chat Completions image input requires image_url")
		}
		imageURL := map[string]any{"url": value.ImageURL}
		if value.Detail != "" {
			imageURL["detail"] = value.Detail
		}
		return map[string]any{"type": "image_url", "image_url": imageURL}, nil
	case model.InputAudio:
		if value.Format != "wav" && value.Format != "mp3" {
			return nil, fmt.Errorf("unsupported Chat Completions audio format %q", value.Format)
		}
		return map[string]any{
			"type":        "input_audio",
			"input_audio": map[string]any{"data": value.Data, "format": value.Format},
		}, nil
	default:
		return nil, fmt.Errorf("Chat Completions does not support content part %T", part)
	}
}

func chatToolOutputContent(output model.ToolOutput) (string, []map[string]any, error) {
	if output.Text != nil {
		return *output.Text, nil, nil
	}
	var text strings.Builder
	var media []map[string]any
	for _, part := range output.Parts {
		switch value := part.(type) {
		case model.InputText:
			if text.Len() > 0 && value.Text != "" {
				text.WriteByte('\n')
			}
			text.WriteString(value.Text)
		case model.OutputText:
			if text.Len() > 0 && value.Text != "" {
				text.WriteByte('\n')
			}
			text.WriteString(value.Text)
		case model.ReasoningText:
			if text.Len() > 0 && value.Text != "" {
				text.WriteByte('\n')
			}
			text.WriteString(value.Text)
		case model.InputImage, model.InputAudio:
			mapped, err := chatContentPart(value)
			if err != nil {
				return "", nil, err
			}
			media = append(media, mapped)
		default:
			return "", nil, fmt.Errorf("Chat Completions does not support tool output part %T", part)
		}
	}
	return text.String(), media, nil
}

func chatToolChoice(choice model.ToolChoice) (any, error) {
	if choice.Mode != nil {
		switch *choice.Mode {
		case "auto", "none", "required":
			return *choice.Mode, nil
		default:
			return nil, fmt.Errorf("unsupported Chat Completions tool choice %q", *choice.Mode)
		}
	}
	if choice.Named != nil {
		return map[string]any{"type": "function", "function": map[string]any{"name": choice.Named.Name}}, nil
	}
	if len(choice.Raw) > 0 {
		var raw any
		if err := json.Unmarshal(choice.Raw, &raw); err != nil {
			return nil, fmt.Errorf("decode Chat Completions tool choice: %w", err)
		}
		return raw, nil
	}
	return nil, nil
}

func chatResponseFormat(format model.ResponseTextFormat) (map[string]any, error) {
	switch format.Type {
	case "", model.TextFormatText:
		return nil, nil
	case model.TextFormatJSONObject:
		return map[string]any{"type": "json_object"}, nil
	case model.TextFormatJSONSchema:
		if len(format.Schema) == 0 {
			return nil, errors.New("Chat Completions json_schema output requires a schema")
		}
		name := strings.TrimSpace(format.Name)
		if name == "" {
			name = "response"
		}
		schemaObj := map[string]any{
			"name":   name,
			"schema": json.RawMessage(format.Schema),
		}
		if format.Strict != nil {
			schemaObj["strict"] = *format.Strict
		}
		return map[string]any{"type": "json_schema", "json_schema": schemaObj}, nil
	default:
		return nil, fmt.Errorf("unsupported Chat Completions text format %q", format.Type)
	}
}
