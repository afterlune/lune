package modelruntime

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/afterlune/lune/app/internal/host/model"
)

// CloneResponseInput copies the input while preserving typed and unknown
// multimodal items. Agent state cloning uses this instead of a JSON round trip.
func CloneResponseInput(input model.ResponseInput) (model.ResponseInput, error) {
	if input.Text != nil && input.Items != nil {
		return model.ResponseInput{}, errors.New("responses input cannot contain both text and items")
	}
	clone := model.ResponseInput{Items: cloneSlice(input.Items)}
	if input.Text != nil {
		text := *input.Text
		clone.Text = &text
	}
	for index, item := range input.Items {
		cloned, err := cloneInputItem(item)
		if err != nil {
			return model.ResponseInput{}, fmt.Errorf("clone input item %d: %w", index, err)
		}
		clone.Items[index] = cloned
	}
	return clone, nil
}

// CloneModelResponse deep-copies the provider response retained in agent state.
func CloneModelResponse(response *model.ModelResponse) (*model.ModelResponse, error) {
	if response == nil {
		return nil, nil
	}
	clone := *response
	if response.ProviderContext != nil {
		native := *response.ProviderContext
		native.Payload = cloneJSON(native.Payload)
		clone.ProviderContext = &native
	}
	if response.Error != nil {
		errorValue := *response.Error
		clone.Error = &errorValue
	}
	if response.IncompleteDetails != nil {
		details := *response.IncompleteDetails
		clone.IncompleteDetails = &details
	}
	if response.PreviousResponseID != nil {
		id := *response.PreviousResponseID
		clone.PreviousResponseID = &id
	}
	if response.Output != nil {
		clone.Output = make([]model.ResponseOutputItem, len(response.Output))
		for index, item := range response.Output {
			cloned, err := cloneResponseOutputItem(item)
			if err != nil {
				return nil, fmt.Errorf("clone response output %d: %w", index, err)
			}
			clone.Output[index] = cloned
		}
	}
	return &clone, nil
}

func cloneInputItem(item model.InputItem) (model.InputItem, error) {
	switch item := item.(type) {
	case model.ProviderContext:
		raw, err := cloneRawMessage(item.Payload)
		item.Payload = raw
		return item, err
	case model.InputMessage:
		content, err := cloneMessageContent(item.Content)
		item.Content = content
		return item, err
	case *model.InputMessage:
		if item == nil {
			return model.UnknownInputItem{Raw: json.RawMessage("null")}, nil
		}
		cloned, err := cloneInputItem(*item)
		if err != nil {
			return nil, err
		}
		value := cloned.(model.InputMessage)
		return &value, nil
	case *model.InputFunctionCall:
		if item == nil {
			return model.UnknownInputItem{Raw: json.RawMessage("null")}, nil
		}
		return clonePointer(item), nil
	case *model.InputCustomToolCall:
		if item == nil {
			return model.UnknownInputItem{Raw: json.RawMessage("null")}, nil
		}
		return clonePointer(item), nil
	case model.InputFunctionCallOutput:
		output, err := cloneToolOutput(item.Output)
		if err != nil {
			return nil, err
		}
		item.Output = output
		item.TranscriptOnly, err = cloneContentParts(item.TranscriptOnly)
		return item, err
	case *model.InputFunctionCallOutput:
		if item == nil {
			return model.UnknownInputItem{Raw: json.RawMessage("null")}, nil
		}
		cloned, err := cloneInputItem(*item)
		if err != nil {
			return nil, err
		}
		value := cloned.(model.InputFunctionCallOutput)
		return &value, nil
	case model.InputCustomToolCallOutput:
		output, err := cloneToolOutput(item.Output)
		item.Output = output
		return item, err
	case *model.InputCustomToolCallOutput:
		if item == nil {
			return model.UnknownInputItem{Raw: json.RawMessage("null")}, nil
		}
		cloned, err := cloneInputItem(*item)
		if err != nil {
			return nil, err
		}
		value := cloned.(model.InputCustomToolCallOutput)
		return &value, nil
	case model.InputReasoning:
		item.Content = cloneSlice(item.Content)
		return item, nil
	case *model.InputReasoning:
		if item == nil {
			return model.UnknownInputItem{Raw: json.RawMessage("null")}, nil
		}
		value := *item
		value.Content = cloneSlice(item.Content)
		return &value, nil
	case model.UnknownInputItem:
		raw, err := cloneRawMessage(item.Raw)
		item.Raw = raw
		return item, err
	case *model.UnknownInputItem:
		if item == nil {
			return model.UnknownInputItem{Raw: json.RawMessage("null")}, nil
		}
		cloned, err := cloneInputItem(*item)
		if err != nil {
			return nil, err
		}
		value := cloned.(model.UnknownInputItem)
		return &value, nil
	case model.InputFunctionCall, model.InputCustomToolCall:
		return item, nil
	default:
		encoded, err := json.Marshal(item)
		if err != nil {
			return nil, err
		}
		return model.DecodeInputItem(encoded)
	}
}

func cloneMessageContent(content model.MessageContent) (model.MessageContent, error) {
	if content.Text != nil && content.Parts != nil {
		return model.MessageContent{}, errors.New("message content cannot contain both text and parts")
	}
	clone := model.MessageContent{Parts: make([]model.ContentPart, len(content.Parts))}
	if content.Parts == nil {
		clone.Parts = nil
	}
	if content.Text != nil {
		text := *content.Text
		clone.Text = &text
	}
	for index, part := range content.Parts {
		cloned, err := cloneContentPart(part)
		if err != nil {
			return model.MessageContent{}, fmt.Errorf("clone content part %d: %w", index, err)
		}
		clone.Parts[index] = cloned
	}
	return clone, nil
}

// ImportToolOutput copies untrusted extension data and normalizes content
// to the value types consumed by attachment limits, estimates and adapters.
// In-memory checkpoint copies separately preserve their original Go types.
func ImportToolOutput(output model.ToolOutput) (model.ToolOutput, error) {
	clone, err := CloneToolOutput(output)
	if err != nil {
		return model.ToolOutput{}, err
	}
	for i, part := range clone.Parts {
		switch p := part.(type) {
		case *model.InputText:
			clone.Parts[i] = *p
		case *model.InputImage:
			clone.Parts[i] = *p
		case *model.InputAudio:
			clone.Parts[i] = *p
		case *model.InputVideo:
			clone.Parts[i] = *p
		case *model.ReasoningText:
			clone.Parts[i] = *p
		case *model.OutputText:
			clone.Parts[i] = *p
		case model.UnknownContentPart:
			clone.Parts[i], err = decodeMessageContentPart(p.Raw)
		case *model.UnknownContentPart:
			clone.Parts[i], err = decodeMessageContentPart(p.Raw)
		}
		if err != nil {
			return model.ToolOutput{}, fmt.Errorf("decode tool output part %d: %w", i, err)
		}
	}
	return clone, nil
}

// CloneToolOutput deep-clones a model ToolOutput value.
func CloneToolOutput(output model.ToolOutput) (model.ToolOutput, error) {
	return cloneToolOutput(output)
}

func cloneToolOutput(output model.ToolOutput) (model.ToolOutput, error) {
	if output.Text != nil && output.Parts != nil {
		return model.ToolOutput{}, errors.New("tool output cannot contain both text and parts")
	}
	clone := model.ToolOutput{Parts: make([]model.ContentPart, len(output.Parts))}
	if output.Parts == nil {
		clone.Parts = nil
	}
	if output.Text != nil {
		text := *output.Text
		clone.Text = &text
	}
	for index, part := range output.Parts {
		cloned, err := cloneContentPart(part)
		if err != nil {
			return model.ToolOutput{}, fmt.Errorf("clone tool output part %d: %w", index, err)
		}
		clone.Parts[index] = cloned
	}
	return clone, nil
}

func cloneContentParts(parts []model.ContentPart) ([]model.ContentPart, error) {
	if parts == nil {
		return nil, nil
	}
	cloned := make([]model.ContentPart, len(parts))
	for index, part := range parts {
		copy, err := cloneContentPart(part)
		if err != nil {
			return nil, fmt.Errorf("clone content part %d: %w", index, err)
		}
		cloned[index] = copy
	}
	return cloned, nil
}

func cloneContentPart(part model.ContentPart) (model.ContentPart, error) {
	switch part := part.(type) {
	case model.OutputText:
		part.Annotations = cloneSlice(part.Annotations)
		for index, annotation := range part.Annotations {
			cloned, err := cloneRawMessage(annotation)
			if err != nil {
				return nil, fmt.Errorf("clone annotation %d: %w", index, err)
			}
			part.Annotations[index] = cloned
		}
		return part, nil
	case model.UnknownContentPart:
		raw, err := cloneRawMessage(part.Raw)
		part.Raw = raw
		return part, err
	case *model.UnknownContentPart:
		if part == nil {
			return model.UnknownContentPart{Raw: json.RawMessage("null")}, nil
		}
		cloned, err := cloneContentPart(*part)
		if err != nil {
			return nil, err
		}
		value := cloned.(model.UnknownContentPart)
		return &value, nil
	case model.InputText:
		return part, nil
	case *model.InputText:
		if part == nil {
			return model.UnknownContentPart{Raw: json.RawMessage("null")}, nil
		}
		return clonePointer(part), nil
	case model.InputImage:
		return part, nil
	case *model.InputImage:
		if part == nil {
			return model.UnknownContentPart{Raw: json.RawMessage("null")}, nil
		}
		return clonePointer(part), nil
	case model.InputAudio:
		return part, nil
	case *model.InputAudio:
		if part == nil {
			return model.UnknownContentPart{Raw: json.RawMessage("null")}, nil
		}
		return clonePointer(part), nil
	case model.InputVideo:
		return part, nil
	case *model.InputVideo:
		if part == nil {
			return model.UnknownContentPart{Raw: json.RawMessage("null")}, nil
		}
		return clonePointer(part), nil
	case model.ReasoningText:
		return part, nil
	case *model.ReasoningText:
		if part == nil {
			return model.UnknownContentPart{Raw: json.RawMessage("null")}, nil
		}
		return clonePointer(part), nil
	default:
		encoded, err := json.Marshal(part)
		if err != nil {
			return nil, err
		}
		return decodeMessageContentPart(encoded)
	}
}

func cloneResponseOutputItem(item model.ResponseOutputItem) (model.ResponseOutputItem, error) {
	switch item := item.(type) {
	case model.OutputMessage:
		if item.Content != nil {
			content := make([]model.OutputContentPart, len(item.Content))
			for index, part := range item.Content {
				cloned, err := cloneOutputContentPart(part)
				if err != nil {
					return nil, fmt.Errorf("clone output content %d: %w", index, err)
				}
				content[index] = cloned
			}
			item.Content = content
		}
		return item, nil
	case model.OutputReasoning:
		item.Content = cloneSlice(item.Content)
		item.Summary = cloneSlice(item.Summary)
		return item, nil
	case model.UnknownOutputItem:
		raw, err := cloneRawMessage(item.Raw)
		item.Raw = raw
		return item, err
	case *model.OutputMessage:
		if item == nil {
			return model.UnknownOutputItem{Raw: json.RawMessage("null")}, nil
		}
		cloned, err := cloneResponseOutputItem(*item)
		if err != nil {
			return nil, err
		}
		value := cloned.(model.OutputMessage)
		return &value, nil
	case *model.OutputReasoning:
		if item == nil {
			return model.UnknownOutputItem{Raw: json.RawMessage("null")}, nil
		}
		cloned, err := cloneResponseOutputItem(*item)
		if err != nil {
			return nil, err
		}
		value := cloned.(model.OutputReasoning)
		return &value, nil
	case *model.UnknownOutputItem:
		if item == nil {
			return model.UnknownOutputItem{Raw: json.RawMessage("null")}, nil
		}
		cloned, err := cloneResponseOutputItem(*item)
		if err != nil {
			return nil, err
		}
		value := cloned.(model.UnknownOutputItem)
		return &value, nil
	case model.OutputFunctionCall, model.OutputCustomToolCall, model.OutputCompaction:
		return item, nil
	case *model.OutputFunctionCall:
		if item == nil {
			return model.UnknownOutputItem{Raw: json.RawMessage("null")}, nil
		}
		return clonePointer(item), nil
	case *model.OutputCustomToolCall:
		if item == nil {
			return model.UnknownOutputItem{Raw: json.RawMessage("null")}, nil
		}
		return clonePointer(item), nil
	case *model.OutputCompaction:
		if item == nil {
			return model.UnknownOutputItem{Raw: json.RawMessage("null")}, nil
		}
		return clonePointer(item), nil
	default:
		encoded, err := json.Marshal(item)
		if err != nil {
			return nil, err
		}
		return decodeModelResponseOutputItem(encoded)
	}
}

func cloneOutputContentPart(part model.OutputContentPart) (model.OutputContentPart, error) {
	switch part := part.(type) {
	case model.OutputText:
		cloned, err := cloneContentPart(part)
		if err != nil {
			return nil, err
		}
		return cloned.(model.OutputText), nil
	case model.UnknownOutputContentPart:
		raw, err := cloneRawMessage(part.Raw)
		part.Raw = raw
		return part, err
	case *model.OutputText:
		if part == nil {
			return model.UnknownOutputContentPart{Raw: json.RawMessage("null")}, nil
		}
		cloned, err := cloneContentPart(*part)
		if err != nil {
			return nil, err
		}
		value := cloned.(model.OutputText)
		return &value, nil
	case *model.UnknownOutputContentPart:
		if part == nil {
			return model.UnknownOutputContentPart{Raw: json.RawMessage("null")}, nil
		}
		cloned, err := cloneOutputContentPart(*part)
		if err != nil {
			return nil, err
		}
		value := cloned.(model.UnknownOutputContentPart)
		return &value, nil
	default:
		encoded, err := json.Marshal(part)
		if err != nil {
			return nil, err
		}
		return decodeModelOutputContentPart(encoded)
	}
}

func decodeMessageContentPart(encoded []byte) (model.ContentPart, error) {
	wrapped := wrapJSONArrayItem(encoded)
	var content model.MessageContent
	if err := json.Unmarshal(wrapped, &content); err != nil {
		return nil, err
	}
	if len(content.Parts) != 1 {
		return nil, errors.New("expected one content part")
	}
	return content.Parts[0], nil
}

func decodeModelResponseOutputItem(encoded []byte) (model.ResponseOutputItem, error) {
	var response model.ModelResponse
	wrapped := append([]byte(`{"output":[`), encoded...)
	wrapped = append(wrapped, ']', '}')
	if err := json.Unmarshal(wrapped, &response); err != nil {
		return nil, err
	}
	if len(response.Output) != 1 {
		return nil, errors.New("expected one response output item")
	}
	return response.Output[0], nil
}

func decodeModelOutputContentPart(encoded []byte) (model.OutputContentPart, error) {
	var output model.OutputMessage
	wrapped := append([]byte(`{"content":[`), encoded...)
	wrapped = append(wrapped, ']', '}')
	if err := json.Unmarshal(wrapped, &output); err != nil {
		return nil, err
	}
	if len(output.Content) != 1 {
		return nil, errors.New("expected one output content part")
	}
	return output.Content[0], nil
}

func wrapJSONArrayItem(encoded []byte) []byte {
	wrapped := make([]byte, 0, len(encoded)+2)
	wrapped = append(wrapped, '[')
	wrapped = append(wrapped, encoded...)
	return append(wrapped, ']')
}

func cloneRawMessage(raw json.RawMessage) (json.RawMessage, error) {
	if !json.Valid(raw) {
		return nil, errors.New("invalid JSON raw message")
	}
	return append(json.RawMessage(nil), raw...), nil
}

func cloneSlice[T any](items []T) []T {
	if items == nil {
		return nil
	}
	return append([]T{}, items...)
}

func clonePointer[T any](value *T) *T {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func cloneJSON(data []byte) json.RawMessage {
	return append(json.RawMessage(nil), data...)
}
