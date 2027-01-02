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
		estimate.addItems(request.Input.Items)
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
	e.addItems(items)
	// Allow for provider role and per-item framing.
	return e.value() + 16*int64(len(items))
}

type tokenEstimator struct {
	reserveText bool
	tokens      int64
	asciiSize   int64
}

// DraftEstimator prices successive edits to the user text before a fixed
// suffix. Only the first ASCII run can join the end of the editable text.
// The returned function retains counts, never the reference or file bodies.
func DraftEstimator(suffix string, images int) func(string) int64 {
	leading := 0
	for leading < len(suffix) && suffix[leading] <= unicode.MaxASCII {
		leading++
	}
	var fixed tokenEstimator
	fixed.add(suffix[leading:])
	for range images {
		fixed.addContentPart(model.InputImage{})
	}
	tail := fixed.value()
	return func(prompt string) int64 {
		var estimate tokenEstimator
		estimate.add(string(model.RoleUser))
		estimate.add(prompt)
		estimate.asciiSize += int64(leading)
		return estimate.value() + tail
	}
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

// Native state and its portable fallback describe the same exchange. Until
// measured, budget the larger representation, never both or neither.
func (estimate *tokenEstimator) addItems(items []model.InputItem) {
	for len(items) > 0 {
		item := normalizedEstimateItem(items[0])
		items = items[1:]
		native, ok := item.(model.ProviderContext)
		if !ok || native.ItemCount <= 0 || native.ItemCount > len(items) {
			estimate.addInputItem(item)
			continue
		}
		opaque := tokenEstimator{reserveText: estimate.reserveText}
		opaque.addInputItem(native)
		portable := tokenEstimator{reserveText: estimate.reserveText}
		for _, part := range items[:native.ItemCount] {
			portable.addInputItem(normalizedEstimateItem(part))
		}
		estimate.tokens += max(opaque.value(), portable.value())
		items = items[native.ItemCount:]
	}
}

func normalizedEstimateItem(item model.InputItem) model.InputItem {
	if native, ok := item.(*model.ProviderContext); ok && native != nil {
		return *native
	}

	// Response history stores JSON to preserve provider fields. Count
	// portable items identically before and after checkpoint decoding.
	if raw, ok := item.(model.UnknownInputItem); ok {
		if parsed, err := model.DecodeInputItem(raw.Raw); err == nil {
			item = parsed
		}
	}
	return item
}

func (estimate *tokenEstimator) addInputItem(item model.InputItem) {
	switch item := item.(type) {
	case model.UnknownInputItem:
		// A native checkpoint is opaque. Until usage is measured reserve its
		// serialized size with the same heuristic used for other wire data.
		if kind, _ := itemHeader(item); kind == "compaction" {
			estimate.add(string(item.Raw))
		}
	case model.ProviderContext:
		estimate.add(string(item.Payload))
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
