package chatcompletions

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"

	wire "github.com/afterlune/lune/app/internal/host/model/transport"
	"github.com/afterlune/lune/app/internal/host/model"
)

const maxStreamBytes = 16 << 20

type streamToolCall struct {
	index     int
	id        string
	name      string
	args      strings.Builder
	started   bool
}

func readChatStream(ctx context.Context, body io.Reader, emit func(model.ModelStreamEvent) error, fallbackModel string) (*model.ModelResponse, error) {
	response := &model.ModelResponse{Object: "response", Status: "in_progress", Model: fallbackModel}
	var text strings.Builder
	var reasoning strings.Builder
	toolCalls := make(map[int]*streamToolCall)
	var finishReason string
	var sawDone bool
	var totalBytes int

	push := func(event model.ModelStreamEvent) error {
		if emit != nil {
			return emit(event)
		}
		return nil
	}

	err := wire.ScanSSE(ctx, body, func(_ string, data string) error {
		totalBytes += len(data)
		if totalBytes > maxStreamBytes {
			return wire.ProtocolError("response_too_large", nil)
		}
		trimmed := strings.TrimSpace(data)
		if trimmed == "" {
			return nil
		}
		if trimmed == "[DONE]" {
			sawDone = true
			return nil
		}
		var chunk struct {
			ID      string `json:"id"`
			Model   string `json:"model"`
			Choices []struct {
				Index        int    `json:"index"`
				FinishReason string `json:"finish_reason"`
				Delta        struct {
					Role             string `json:"role"`
					Content          string `json:"content"`
					Reasoning        string `json:"reasoning"`
					ReasoningContent string `json:"reasoning_content"`
					ToolCalls        []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Type     string `json:"type"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *wireUsage `json:"usage"`
			Error *struct {
				Message string `json:"message"`
				Type    string `json:"type"`
				Code    any    `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(trimmed), &chunk); err != nil {
			return wire.ProtocolError("invalid_json", fmt.Errorf("decode Chat Completions stream chunk: %w", err))
		}
		if chunk.Error != nil && chunk.Error.Message != "" {
			return &model.RequestError{Category: model.ErrorInvalidRequest, Code: fmt.Sprint(chunk.Error.Code)}
		}
		if chunk.ID != "" {
			response.ID = chunk.ID
		}
		if strings.TrimSpace(chunk.Model) != "" {
			response.Model = chunk.Model
		}
		if chunk.Usage != nil {
			response.Usage = chunk.Usage.toModelUsage()
		}
		if len(chunk.Choices) == 0 {
			return nil
		}
		choice := chunk.Choices[0]
		if choice.FinishReason != "" {
			finishReason = choice.FinishReason
		}
		reasoningDelta := choice.Delta.ReasoningContent
		if reasoningDelta == "" {
			reasoningDelta = choice.Delta.Reasoning
		}
		if reasoningDelta != "" {
			reasoning.WriteString(reasoningDelta)
			if err := push(model.ModelStreamEvent{Type: model.ModelStreamReasoningDelta, Delta: reasoningDelta}); err != nil {
				return err
			}
		}
		if choice.Delta.Content != "" {
			text.WriteString(choice.Delta.Content)
			if err := push(model.ModelStreamEvent{Type: model.ModelStreamTextDelta, Delta: choice.Delta.Content}); err != nil {
				return err
			}
		}
		for _, tc := range choice.Delta.ToolCalls {
			state := toolCalls[tc.Index]
			if state == nil {
				state = &streamToolCall{index: tc.Index}
				toolCalls[tc.Index] = state
			}
			if tc.ID != "" {
				state.id = tc.ID
			}
			if tc.Function.Name != "" {
				state.name = tc.Function.Name
			}
			if !state.started && (state.name != "" || state.id != "") {
				state.started = true
				idx := tc.Index
				if err := push(model.ModelStreamEvent{
					Type:        model.ModelStreamToolStarted,
					OutputIndex: &idx,
					ItemID:      state.id,
					ToolCall:    &model.OutputFunctionCall{CallID: state.id, Name: state.name},
				}); err != nil {
					return err
				}
			}
			if tc.Function.Arguments != "" {
				state.args.WriteString(tc.Function.Arguments)
				idx := tc.Index
				if err := push(model.ModelStreamEvent{
					Type:        model.ModelStreamToolDelta,
					OutputIndex: &idx,
					ItemID:      state.id,
					Delta:       tc.Function.Arguments,
				}); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return response, err
	}
	if !sawDone && finishReason == "" {
		return response, wire.TransportError(io.ErrUnexpectedEOF)
	}
	if reasoning.Len() > 0 {
		response.Output = append(response.Output, model.OutputReasoning{
			Content: []model.ReasoningText{{Text: reasoning.String()}},
		})
	}
	if text.Len() > 0 {
		response.Output = append(response.Output, model.OutputMessage{
			Role:    model.RoleAssistant,
			Content: []model.OutputContentPart{model.OutputText{Text: text.String()}},
		})
	}
	if len(toolCalls) > 0 {
		indices := make([]int, 0, len(toolCalls))
		for index := range toolCalls {
			indices = append(indices, index)
		}
		sort.Ints(indices)
		for _, index := range indices {
			state := toolCalls[index]
			callID := state.id
			if callID == "" {
				callID = fmt.Sprintf("call_%d", index)
			}
			args := state.args.String()
			if args == "" {
				args = "{}"
			}
			response.Output = append(response.Output, model.OutputFunctionCall{
				CallID:    callID,
				Name:      state.name,
				Arguments: args,
			})
		}
	}
	if finishReason == "length" {
		response.Status = "incomplete"
		response.IncompleteDetails = &model.IncompleteDetails{Reason: "max_output_tokens"}
	} else {
		response.Status = "completed"
	}
	if err := push(model.ModelStreamEvent{Type: model.ModelStreamCompleted, Response: response}); err != nil {
		return response, err
	}
	return response, nil
}
