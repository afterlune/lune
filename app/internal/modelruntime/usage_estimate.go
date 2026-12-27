package modelruntime

import (
	"encoding/json"
	"strings"
	"unicode"

	"github.com/afterlune/lune/app/internal/host/model"
)

// EstimateInputTokens makes a provider-neutral estimate from the request sent to
// the provider, including conservative fixed-range estimates for image, audio and video
// content parts. Server-reported usage remains authoritative.
func EstimateInputTokens(request model.ModelRequest) int64 {
	estimate := tokenEstimator{}
	estimate.add(request.Instructions)
	if request.Input != nil {
		if request.Input.Text != nil {
			estimate.add(*request.Input.Text)
		}
		for _, item := range request.Input.Items {
			estimate.addInputItem(item)
		}
	}
	for _, tool := range request.Tools {
		estimate.addJSON(tool)
	}
	if request.Text != nil {
		estimate.addJSON(request.Text)
	}
	if request.ToolChoice != nil {
		estimate.addJSON(request.ToolChoice)
	}
	return estimate.value()
}

// AddedInputBudget reserves new text by bytes while preserving normal
// media accounting. For an already measured prefix, the only uncertain
// part is the appended exchange, including raw provider replay messages.
func AddedInputBudget(items []model.InputItem) int64 {
	e := tokenEstimator{reserveText: true}
	for _, item := range items {
		e.addInputItem(item)
		// Allow for provider role and per-item framing.
		e.tokens += 16
	}
	return e.value()
}

type tokenEstimator struct {
	reserveText bool
	tokens      int64
	asciiSize   int64
}

func (estimate *tokenEstimator) add(text string) {
	if estimate.reserveText {
		estimate.tokens += int64(len(text))
		return
	}
	for _, character := range text {
		switch {
		case character <= unicode.MaxASCII:
			estimate.asciiSize++
		case unicode.In(character, unicode.Han, unicode.Hangul, unicode.Hiragana, unicode.Katakana):
			estimate.flushASCII()
			estimate.tokens++
		case unicode.IsLetter(character) || unicode.IsNumber(character) || unicode.IsPunct(character):
			estimate.flushASCII()
			estimate.tokens++
		default:
			estimate.flushASCII()
			estimate.tokens += 2
		}
	}
}

func (estimate *tokenEstimator) addJSON(value any) {
	encoded, err := json.Marshal(value)
	if err == nil {
		estimate.add(string(encoded))
	}
}

func (estimate *tokenEstimator) addInputItem(item model.InputItem) {
	// Response history stores JSON to preserve provider fields. Count
	// portable items identically before and after checkpoint decoding.
	if raw, ok := item.(model.UnknownInputItem); ok {
		if parsed, err := model.DecodeInputItem(raw.Raw); err == nil {
			item = parsed
		}
	}
	switch item := item.(type) {
	case model.ProviderContext:
		// The portable items already account for the visible text.
	case model.InputMessage:
		estimate.add(string(item.Role))
		if item.Content.Text != nil {
			estimate.add(*item.Content.Text)
		}
		for _, part := range item.Content.Parts {
			estimate.addContentPart(part)
		}
	case model.InputFunctionCall:
		estimate.add(item.Name)
		estimate.add(item.Arguments)
	case model.InputFunctionCallOutput:
		estimate.addToolOutput(item.Output)
	case model.InputCustomToolCall:
		estimate.add(item.Name)
		estimate.add(item.Input)
	case model.InputCustomToolCallOutput:
		estimate.addToolOutput(item.Output)
	case model.InputReasoning:
		for _, part := range item.Content {
			estimate.add(part.Text)
		}
	case model.InputAdditionalTools:
		estimate.addJSON(item.Tools)
	}
}

func (estimate *tokenEstimator) addContentPart(part model.ContentPart) {
	switch part := part.(type) {
	case model.InputText:
		estimate.add(part.Text)
	case model.OutputText:
		estimate.add(part.Text)
	case model.ReasoningText:
		estimate.add(part.Text)
	case model.InputImage:
		estimate.flushASCII()
		if strings.EqualFold(part.Detail, "low") {
			estimate.tokens += 256
		} else {
			estimate.tokens += 1024
		}
	case model.InputAudio:
		estimate.addEncodedMedia(len(part.Data))
	case model.InputVideo:
		estimate.addEncodedMedia(len(part.Data))
	}
}

// Encoded length is a bounded fallback when duration is unavailable.
func (estimate *tokenEstimator) addEncodedMedia(size int) {
	estimate.flushASCII()
	tokens := int64(size) / 256
	if tokens < 256 {
		tokens = 256
	} else if tokens > 16384 {
		tokens = 16384
	}
	estimate.tokens += tokens
}

func (estimate *tokenEstimator) addToolOutput(output model.ToolOutput) {
	if output.Text != nil {
		estimate.add(*output.Text)
	}
	for _, part := range output.Parts {
		estimate.addContentPart(part)
	}
}

func (estimate *tokenEstimator) flushASCII() {
	if estimate.asciiSize > 0 {
		estimate.tokens += (estimate.asciiSize + 3) / 4
		estimate.asciiSize = 0
	}
}

func (estimate *tokenEstimator) value() int64 {
	estimate.flushASCII()
	return estimate.tokens
}
