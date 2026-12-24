package modelruntime

import (
	"encoding/json"
	"fmt"

	"github.com/afterlune/lune/app/internal/host/model"
)

// AppendResponseHistory stores the provider continuation and normalized output
// together, while leaving the session transcript independent.
func AppendResponseHistory(history []model.InputItem, response *model.ModelResponse) ([]model.InputItem, error) {
	if response.ProviderContext != nil {
		context := *response.ProviderContext
		if context.Protocol == "" || !json.Valid(context.Payload) {
			return nil, fmt.Errorf("invalid provider response context")
		}
		context.ItemCount = len(response.Output)
		context.Payload = cloneJSON(context.Payload)
		history = append(history, context)
	}
	for _, item := range response.Output {
		encoded, err := json.Marshal(item)
		if err != nil {
			return nil, fmt.Errorf("encode response history: %w", err)
		}
		history = append(history, model.UnknownInputItem{Raw: encoded})
	}
	return history, nil
}

// ToolBoundary identifies calls that must stay paired across compaction.
// An output can still be a split barrier when its call ID is missing.
func ToolBoundary(item model.InputItem) (id string, output bool) {
	switch v := item.(type) {
	case model.InputFunctionCall:
		return v.CallID, false
	case model.InputCustomToolCall:
		return v.CallID, false
	case model.InputFunctionCallOutput:
		return v.CallID, true
	case model.InputCustomToolCallOutput:
		return v.CallID, true
	case model.UnknownInputItem:
		typ, id := itemHeader(v)
		switch typ {
		case "function_call", "custom_tool_call":
			return id, false
		case "function_call_output", "custom_tool_call_output":
			return id, true
		}
	}
	return "", false
}

// FunctionCallID excludes custom calls whose outputs cannot be summarized as function results.
func FunctionCallID(item model.InputItem) string {
	switch v := item.(type) {
	case model.InputFunctionCall:
		return v.CallID
	case model.UnknownInputItem:
		if typ, id := itemHeader(v); typ == "function_call" {
			return id
		}
	}
	return ""
}

func IsReasoningItem(item model.InputItem) bool {
	switch v := item.(type) {
	case model.InputReasoning:
		return true
	case model.UnknownInputItem:
		typ, _ := itemHeader(v)
		return typ == "reasoning"
	}
	return false
}

func itemHeader(v model.UnknownInputItem) (string, string) {
	var header struct {
		Type   string `json:"type"`
		CallID string `json:"call_id"`
	}
	if json.Unmarshal(v.Raw, &header) != nil {
		return "", ""
	}
	return header.Type, header.CallID
}

// PruneHistoryBeforeLatestCompaction keeps the latest opaque server state and
// the output that followed it. This agent uses stateless input-array chaining,
// so items before that state would otherwise be resent on every turn.
func PruneHistoryBeforeLatestCompaction(history model.ResponseInput) model.ResponseInput {
	latest := -1
	for index, item := range history.Items {
		unknown, ok := item.(model.UnknownInputItem)
		if !ok {
			continue
		}
		if typ, _ := itemHeader(unknown); typ == "compaction" {
			latest = index
		}
	}
	if latest <= 0 {
		return history
	}
	return *model.NewResponseInputItems(history.Items[latest:]...)
}
