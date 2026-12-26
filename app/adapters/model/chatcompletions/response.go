package chatcompletions

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/afterlune/lune/app/internal/host/model"
	wireTransport "github.com/afterlune/lune/app/internal/host/model/transport"
)

type wireUsage struct {
	PromptTokens         int64  `json:"prompt_tokens"`
	CompletionTokens     int64  `json:"completion_tokens"`
	TotalTokens          int64  `json:"total_tokens"`
	PromptCacheHitTokens *int64 `json:"prompt_cache_hit_tokens"`
	PromptTokensDetails  *struct {
		CachedTokens *int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails *struct {
		ReasoningTokens int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

func (u wireUsage) toModelUsage() model.ResponseUsage {
	usage := model.ResponseUsage{
		InputTokens:  u.PromptTokens,
		OutputTokens: u.CompletionTokens,
		TotalTokens:  u.TotalTokens,
	}
	if usage.TotalTokens == 0 && (usage.InputTokens > 0 || usage.OutputTokens > 0) {
		usage.TotalTokens = usage.InputTokens + usage.OutputTokens
	}
	// DeepSeek can report hits at the top level. When both fields are
	// present the standard count is authoritative, including explicit zero.
	cached := u.PromptCacheHitTokens
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens != nil {
		cached = u.PromptTokensDetails.CachedTokens
	}
	if cached != nil && *cached >= 0 && *cached <= usage.InputTokens {
		usage.InputTokensDetails = model.CacheReadTokens(cached)
	}
	if u.CompletionTokensDetails != nil {
		usage.OutputTokensDetails.ReasoningTokens = u.CompletionTokensDetails.ReasoningTokens
	}
	return usage
}

func decodeChatResponse(data []byte, fallbackModel string) (*model.ModelResponse, error) {
	var wire struct {
		ID      string `json:"id"`
		Model   string `json:"model"`
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Role             string `json:"role"`
				Content          string `json:"content"`
				Reasoning        string `json:"reasoning"`
				ReasoningContent string `json:"reasoning_content"`
				ToolCalls        []struct {
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage *wireUsage `json:"usage"`
		Error *struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    any    `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return nil, wireTransport.ProtocolError("invalid_json", err)
	}
	if wire.Error != nil && wire.Error.Message != "" {
		return nil, &model.RequestError{Category: model.ErrorInvalidRequest, Code: fmt.Sprint(wire.Error.Code)}
	}
	modelID := strings.TrimSpace(wire.Model)
	if modelID == "" {
		modelID = fallbackModel
	}
	result := &model.ModelResponse{
		ID:     wire.ID,
		Object: "response",
		Model:  modelID,
		Status: "completed",
	}
	if wire.Usage != nil {
		result.Usage = wire.Usage.toModelUsage()
	}
	if len(wire.Choices) == 0 {
		return result, nil
	}
	choice := wire.Choices[0]
	if choice.FinishReason == "length" {
		result.Status = "incomplete"
		result.IncompleteDetails = &model.IncompleteDetails{Reason: "max_output_tokens"}
	}
	reasoning := choice.Message.ReasoningContent
	if reasoning == "" {
		reasoning = choice.Message.Reasoning
	}
	if reasoning != "" {
		result.Output = append(result.Output, model.OutputReasoning{
			Content: []model.ReasoningText{{Text: reasoning}},
		})
	}
	if choice.Message.Content != "" {
		result.Output = append(result.Output, model.OutputMessage{
			Role:    model.RoleAssistant,
			Content: []model.OutputContentPart{model.OutputText{Text: choice.Message.Content}},
		})
	}
	for _, call := range choice.Message.ToolCalls {
		callID := chatCallID(call.ID)
		args := call.Function.Arguments
		if args == "" {
			args = "{}"
		}
		result.Output = append(result.Output, model.OutputFunctionCall{
			CallID:    callID,
			Name:      call.Function.Name,
			Arguments: args,
		})
	}
	return result, nil
}

// Some compatible endpoints omit IDs. The array index repeats each round.
func chatCallID(id string) string {
	if id == "" {
		return "call_" + rand.Text()
	}
	return id
}
