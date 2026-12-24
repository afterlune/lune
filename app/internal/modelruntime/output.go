package modelruntime

import (
	"strings"

	"github.com/afterlune/lune/app/internal/host/model"
)

func ResponseText(output []model.ResponseOutputItem) string {
	var text strings.Builder
	for _, item := range output {
		message, ok := item.(model.OutputMessage)
		if !ok {
			continue
		}
		for _, part := range message.Content {
			if value, ok := part.(model.OutputText); ok {
				text.WriteString(value.Text)
			}
		}
	}
	return text.String()
}

func FunctionCalls(items []model.ResponseOutputItem) []model.OutputFunctionCall {
	calls := make([]model.OutputFunctionCall, 0)
	for _, item := range items {
		if call, ok := item.(model.OutputFunctionCall); ok {
			calls = append(calls, call)
		}
	}
	return calls
}
