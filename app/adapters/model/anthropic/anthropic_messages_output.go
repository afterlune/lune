package anthropic

import (
	"encoding/json"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/model/transport"
)

type anthropicUsage struct {
	InputTokens              int64  `json:"input_tokens"`
	OutputTokens             int64  `json:"output_tokens"`
	CacheReadInputTokens     *int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int64  `json:"cache_creation_input_tokens"`
}

func (u anthropicUsage) responseUsage() model.ResponseUsage {
	details := model.CacheReadTokens(u.CacheReadInputTokens)
	details.CacheCreationTokens = u.CacheCreationInputTokens
	input := u.InputTokens + details.CachedTokens + u.CacheCreationInputTokens
	return model.ResponseUsage{
		InputTokens:        input,
		InputTokensDetails: details,
		OutputTokens:       u.OutputTokens,
		TotalTokens:        input + u.OutputTokens,
	}
}

func decodeAnthropicResponse(data []byte) (*model.ModelResponse, error) {
	var wire struct {
		ID         string            `json:"id"`
		Type       string            `json:"type"`
		Role       string            `json:"role"`
		Model      string            `json:"model"`
		Content    []json.RawMessage `json:"content"`
		StopReason string            `json:"stop_reason"`
		Usage      anthropicUsage    `json:"usage"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return nil, modeltransport.ProtocolError("invalid_json", err)
	}
	result := &model.ModelResponse{
		ID: wire.ID, Object: "response", Model: wire.Model, Status: "completed",
		Usage: wire.Usage.responseUsage(),
	}
	if wire.StopReason == "max_tokens" {
		result.Status = "incomplete"
		result.IncompleteDetails = &model.IncompleteDetails{Reason: "max_output_tokens"}
	}
	for _, raw := range wire.Content {
		var header struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(raw, &header); err != nil {
			return nil, modeltransport.ProtocolError("invalid_json", err)
		}
		switch header.Type {
		case "text":
			var block struct {
				Text string `json:"text"`
			}
			if err := json.Unmarshal(raw, &block); err != nil {
				return nil, modeltransport.ProtocolError("invalid_json", err)
			}
			result.Output = append(result.Output, model.OutputMessage{Role: model.RoleAssistant, Content: []model.OutputContentPart{model.OutputText{Text: block.Text}}})
		case "tool_use":
			var block struct {
				ID    string          `json:"id"`
				Name  string          `json:"name"`
				Input json.RawMessage `json:"input"`
			}
			if err := json.Unmarshal(raw, &block); err != nil {
				return nil, modeltransport.ProtocolError("invalid_json", err)
			}
			result.Output = append(result.Output, model.OutputFunctionCall{CallID: block.ID, Name: block.Name, Arguments: string(block.Input)})
		case "thinking":
			var block struct {
				Thinking  string `json:"thinking"`
				Signature string `json:"signature"`
			}
			if err := json.Unmarshal(raw, &block); err != nil {
				return nil, modeltransport.ProtocolError("invalid_json", err)
			}
			result.Output = append(result.Output, model.OutputReasoning{Content: []model.ReasoningText{{Text: block.Thinking}}, Signature: block.Signature})
		default:
			result.Output = append(result.Output, model.UnknownOutputItem{Raw: cloneJSON(raw)})
		}
	}
	return result, nil
}

func cloneJSON(data []byte) json.RawMessage { return append(json.RawMessage(nil), data...) }
