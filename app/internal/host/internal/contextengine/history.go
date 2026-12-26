// Package contextengine projects display history onto a provider context
// and computes the budget shared by the host and the model loop.
package contextengine

import (
	"encoding/json"
	"fmt"
	"strings"

	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
)

func HasHistory(raw []byte) bool {
	switch strings.TrimSpace(string(raw)) {
	case "", "null", "[]":
		return false
	}
	return true
}

// ForModel filters presentation items without changing the source transcript.
// An invocation owns one tool result. Any extra messages inside its origin
// span are for the user alone, including when the span crosses a page.
func ForModel(src *publicmodel.ResponseInput, origins []storage.Origin) *publicmodel.ResponseInput {
	if src == nil {
		return nil
	}
	var items []publicmodel.InputItem
	for i, item := range src.Items {
		for len(origins) > 0 && origins[0].Start+origins[0].Count <= i {
			origins = origins[1:]
		}
		msg, ok := item.(publicmodel.InputMessage)
		if ok && (msg.DisplayOnly || len(origins) > 0 && origins[0].Start <= i && origins[0].InvocationID != "") {
			if items == nil {
				items = make([]publicmodel.InputItem, 0, len(src.Items))
				items = append(items, src.Items[:i]...)
			}
			continue
		}
		if items != nil {
			items = append(items, item)
		}
	}
	if items == nil {
		return src
	}
	return &publicmodel.ResponseInput{Items: items}
}

// Working projects a persisted local handoff onto portable messages.
// A provider checkpoint alone is opaque and cannot replace the transcript.
func Working(raw json.RawMessage, storedKey, key string, transcript *publicmodel.ResponseInput, origins []storage.Origin) (*publicmodel.ResponseInput, error) {
	if !HasHistory(raw) {
		return ForModel(transcript, origins), nil
	}
	var history publicmodel.ResponseInput
	if err := json.Unmarshal(raw, &history); err != nil {
		if storedKey != key {
			return ForModel(transcript, origins), nil
		}
		return nil, fmt.Errorf("decode provider model context: %w", err)
	}
	if storedKey == key {
		return ForModel(&history, nil), nil
	}
	portable := make([]publicmodel.InputItem, 0, len(history.Items))
	summary := false
	for _, item := range history.Items {
		switch v := item.(type) {
		case publicmodel.InputMessage:
			if v.DisplayOnly {
				continue
			}
			if v.Role == publicmodel.RoleAssistant && v.Content.Text != nil && strings.HasPrefix(*v.Content.Text, "Earlier conversation summary:\n") {
				summary = true
			}
			v.ID, v.Status = "", ""
			portable = append(portable, v)
		case publicmodel.InputFunctionCall:
			v.ID, v.Status = "", ""
			portable = append(portable, v)
		case publicmodel.InputFunctionCallOutput:
			v.ID, v.Status = "", ""
			portable = append(portable, v)
		case publicmodel.InputCustomToolCall:
			v.ID, v.Status = "", ""
			portable = append(portable, v)
		case publicmodel.InputCustomToolCallOutput:
			v.ID, v.Status = "", ""
			portable = append(portable, v)
		case publicmodel.InputReasoning, publicmodel.InputAdditionalTools:
		default:
			return ForModel(transcript, origins), nil
		}
	}
	if !summary {
		return ForModel(transcript, origins), nil
	}
	return publicmodel.NewResponseInputItems(portable...), nil
}
