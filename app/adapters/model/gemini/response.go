package gemini

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/afterlune/lune/app/internal/host/model"
)

const maxStreamBytes = model.MaxStreamBytes

type reply struct {
	response *model.ModelResponse
	native   nativeTurn
	emit     func(model.ModelStreamEvent) error
	finish   string
	size     int
	callIDs  map[string]bool
	text     strings.Builder
}

func newReply(id, scope string, emit func(model.ModelStreamEvent) error) *reply {
	return &reply{
		response: &model.ModelResponse{Object: "response", Model: id, Status: "in_progress"},
		native:   nativeTurn{Scope: scope, Content: content{Role: "model"}},
		emit:     emit, callIDs: make(map[string]bool),
	}
}

func (r *reply) accept(data []byte) error {
	r.size += len(data)
	if r.size > maxStreamBytes {
		return protocolError("response_too_large")
	}
	var chunk struct {
		ResponseID string `json:"responseId"`
		Candidates []struct {
			Content      content `json:"content"`
			FinishReason string  `json:"finishReason"`
		} `json:"candidates"`
		PromptFeedback struct {
			BlockReason string `json:"blockReason"`
		} `json:"promptFeedback"`
		Error *struct {
			Code   int    `json:"code"`
			Status string `json:"status"`
		} `json:"error"`
		Usage *struct {
			Prompt     int64 `json:"promptTokenCount"`
			ToolPrompt int64 `json:"toolUsePromptTokenCount"`
			Cached     int64 `json:"cachedContentTokenCount"`
			Candidates int64 `json:"candidatesTokenCount"`
			Thoughts   int64 `json:"thoughtsTokenCount"`
			Total      int64 `json:"totalTokenCount"`
		} `json:"usageMetadata"`
	}
	if err := json.Unmarshal(data, &chunk); err != nil {
		return protocolError("invalid_response")
	}
	if chunk.Error != nil {
		category := model.ErrorUnknown
		switch chunk.Error.Status {
		case "RESOURCE_EXHAUSTED":
			category = model.ErrorRateLimit
		case "UNAVAILABLE", "INTERNAL":
			category = model.ErrorUnavailable
		case "PERMISSION_DENIED", "UNAUTHENTICATED":
			category = model.ErrorAuthentication
		case "INVALID_ARGUMENT", "FAILED_PRECONDITION":
			category = model.ErrorInvalidRequest
		case "DEADLINE_EXCEEDED":
			category = model.ErrorTimeout
		}
		return &model.RequestError{Category: category, StatusCode: chunk.Error.Code, Code: "gemini_error"}
	}
	if usage := chunk.Usage; usage != nil {
		r.response.Usage = model.ResponseUsage{
			InputTokens: usage.Prompt + usage.ToolPrompt, InputTokensDetails: model.TokenInputDetails{CachedTokens: usage.Cached},
			OutputTokens: usage.Candidates + usage.Thoughts, OutputTokensDetails: model.TokenOutputDetails{ReasoningTokens: usage.Thoughts},
			TotalTokens: usage.Total,
		}
	}
	if chunk.PromptFeedback.BlockReason != "" && chunk.PromptFeedback.BlockReason != "BLOCK_REASON_UNSPECIFIED" {
		return &model.RequestError{Category: model.ErrorInvalidRequest, Code: "prompt_blocked"}
	}
	if chunk.ResponseID != "" {
		r.response.ID = chunk.ResponseID
	}
	if len(chunk.Candidates) == 0 {
		return nil
	}
	if len(chunk.Candidates) != 1 {
		return protocolError("multiple_candidates")
	}
	candidate := chunk.Candidates[0]
	if r.finish != "" && len(candidate.Content.Parts) > 0 {
		return protocolError("content_after_finish")
	}
	for _, raw := range candidate.Content.Parts {
		if err := r.addPart(raw); err != nil {
			return err
		}
	}
	if candidate.FinishReason != "" && candidate.FinishReason != "FINISH_REASON_UNSPECIFIED" {
		if r.finish != "" && r.finish != candidate.FinishReason {
			return protocolError("conflicting_finish_reason")
		}
		r.finish = candidate.FinishReason
	}
	return nil
}

func (r *reply) addPart(raw json.RawMessage) error {
	var value struct {
		Text         *string   `json:"text"`
		Thought      bool      `json:"thought"`
		FunctionCall *toolCall `json:"functionCall"`
	}
	if err := json.Unmarshal(raw, &value); err != nil {
		return protocolError("invalid_part")
	}
	r.native.Content.Parts = append(r.native.Content.Parts, raw)
	if call := value.FunctionCall; call != nil {
		if call.Name == "" {
			return protocolError("missing_tool_name")
		}
		args := strings.TrimSpace(string(call.Args))
		if args == "" {
			args = "{}"
		}
		if args[0] != '{' {
			return protocolError("invalid_tool_arguments")
		}
		id := call.ID
		if id == "" {
			id = "gemini_" + rand.Text()
		}
		if r.callIDs[id] {
			return protocolError("duplicate_tool_id")
		}
		r.callIDs[id] = true
		r.native.CallIDs = append(r.native.CallIDs, id)
		r.flushText()
		normalized := model.OutputFunctionCall{CallID: id, Name: call.Name, Arguments: args}
		index := len(r.response.Output)
		r.response.Output = append(r.response.Output, normalized)
		if err := r.push(model.ModelStreamEvent{Type: model.ModelStreamToolStarted, ItemID: id, OutputIndex: &index, ToolCall: &normalized}); err != nil {
			return err
		}
		if err := r.push(model.ModelStreamEvent{Type: model.ModelStreamToolDelta, ItemID: id, OutputIndex: &index, Delta: args}); err != nil {
			return err
		}
		return r.push(model.ModelStreamEvent{Type: model.ModelStreamToolCompleted, ItemID: id, OutputIndex: &index, ToolCall: &normalized})
	}
	if value.Text != nil && *value.Text != "" {
		kind := model.ModelStreamReasoningDelta
		if !value.Thought {
			r.text.WriteString(*value.Text)
			kind = model.ModelStreamTextDelta
		}
		return r.push(model.ModelStreamEvent{Type: kind, Delta: *value.Text})
	}
	return nil
}

func (r *reply) flushText() {
	if r.text.Len() == 0 {
		return
	}
	r.response.Output = append(r.response.Output, model.OutputMessage{
		Role: model.RoleAssistant, Content: []model.OutputContentPart{model.OutputText{Text: r.text.String()}},
	})
	r.text.Reset()
}

func (r *reply) complete() (*model.ModelResponse, error) {
	r.flushText()
	switch r.finish {
	case "STOP":
		if len(r.response.Output) == 0 {
			return r.response, protocolError("no_output")
		}
		r.response.Status = "completed"
	case "MAX_TOKENS":
		if len(r.native.CallIDs) != 0 {
			return r.response, protocolError("truncated_tool_call")
		}
		r.response.Status = "incomplete"
		r.response.IncompleteDetails = &model.IncompleteDetails{Reason: "max_output_tokens"}
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII", "IMAGE_SAFETY":
		r.response.Status = "failed"
		return r.response, &model.RequestError{Category: model.ErrorInvalidRequest, Code: "candidate_blocked"}
	default:
		r.response.Status = "failed"
		return r.response, protocolError("unexpected_finish_reason")
	}
	publicReply := *r.response
	if err := r.push(model.ModelStreamEvent{Type: model.ModelStreamCompleted, Response: &publicReply}); err != nil {
		return r.response, err
	}
	if len(r.native.Content.Parts) > 0 {
		payload, err := json.Marshal(r.native)
		if err != nil {
			return r.response, fmt.Errorf("encode Gemini continuation: %w", err)
		}
		r.response.ProviderContext = &model.ProviderContext{Protocol: Protocol, Payload: payload}
	}
	return r.response, nil
}

func (r *reply) push(event model.ModelStreamEvent) error {
	if r.emit == nil {
		return nil
	}
	return r.emit(event)
}

func protocolError(code string) error {
	return &model.RequestError{Category: model.ErrorProtocol, Code: code, Cause: errors.New("invalid Gemini model response")}
}
