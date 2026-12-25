// Package contextengine projects display history onto a provider context
// and computes the budget shared by the host and the model loop.
package contextengine

import (
	"encoding/json"
	"fmt"
	"strings"

	publicmodel "github.com/afterlune/lune/app/internal/host/model"
)

func HasHistory(raw []byte) bool {
	switch strings.TrimSpace(string(raw)) {
	case "", "null", "[]":
		return false
	}
	return true
}

// Working projects a persisted local handoff onto portable messages.
// A provider checkpoint alone is opaque and cannot replace the transcript.
func Working(raw json.RawMessage, storedKey, key string, transcript *publicmodel.ResponseInput) (*publicmodel.ResponseInput, error) {
	if !HasHistory(raw) {
		return transcript, nil
	}
	var history publicmodel.ResponseInput
	if err := json.Unmarshal(raw, &history); err != nil {
		if storedKey != key {
			return transcript, nil
		}
		return nil, fmt.Errorf("decode provider model context: %w", err)
	}
	if storedKey == key {
		return &history, nil
	}
	portable := make([]publicmodel.InputItem, 0, len(history.Items))
	summary := false
	for _, item := range history.Items {
		switch v := item.(type) {
		case publicmodel.InputMessage:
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
			return transcript, nil
		}
	}
	if !summary {
		return transcript, nil
	}
	return publicmodel.NewResponseInputItems(portable...), nil
}
