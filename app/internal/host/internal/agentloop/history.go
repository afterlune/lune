package agentloop

import (
	"errors"
	"fmt"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
)

func initialState(history, transcript, input *model.ResponseInput, prefix storage.ConversationPrefix) (State, error) {
	if input == nil {
		return State{}, errors.New("input is nil")
	}
	items, err := responseInputItems(input)
	if err != nil {
		return State{}, err
	}
	if len(items) == 0 {
		return State{}, errors.New("input item list is empty")
	}
	previous, err := responseInputItemsOrEmpty(history)
	if err != nil {
		return State{}, fmt.Errorf("decode model context: %w", err)
	}
	transcriptItems, err := responseInputItemsOrEmpty(transcript)
	if err != nil {
		return State{}, fmt.Errorf("decode transcript: %w", err)
	}
	previous = append(previous, items...)
	// A transcript can seed model context after a profile switch.
	for i, item := range previous {
		if out, ok := item.(model.InputFunctionCallOutput); ok && out.Status == model.ToolCallSkipped {
			if i < prefix.Context.Count {
				prefix.Context = storage.HistoryPrefix{}
			}
			out.Status = ""
			previous[i] = out
		}
	}
	transcriptItems = append(transcriptItems, items...)
	var base storage.HistoryPrefix
	if transcript == nil {
		base = prefix.Transcript
	}
	return State{
		transcriptBase: base, prefix: prefix,
		ContextState: ContextState{History: *model.NewResponseInputItems(previous...),
			Transcript: *model.NewResponseInputItems(transcriptItems...)},
	}, nil
}

func responseInputItemsOrEmpty(input *model.ResponseInput) ([]model.InputItem, error) {
	if input == nil {
		return nil, nil
	}
	if input.Text == nil && input.Items == nil {
		return nil, nil
	}
	if input.Text != nil && input.Items != nil {
		return nil, errors.New("conversation cannot contain both text and items")
	}
	if input.Text != nil {
		return []model.InputItem{model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText(*input.Text)}}, nil
	}
	return append([]model.InputItem(nil), input.Items...), nil
}

func responseInputItems(input *model.ResponseInput) ([]model.InputItem, error) {
	if input.Text != nil && input.Items != nil {
		return nil, errors.New("responses input cannot contain both text and items")
	}
	if input.Text != nil {
		return []model.InputItem{model.InputMessage{
			Role:    model.RoleUser,
			Content: model.NewMessageText(*input.Text),
		}}, nil
	}
	if len(input.Items) == 0 {
		return nil, errors.New("input item list is empty")
	}
	return append([]model.InputItem(nil), input.Items...), nil
}

func ensureTranscript(state *State) {
	if state == nil || state.Transcript.Items != nil || state.Transcript.Text != nil {
		return
	}
	if state.History.Text != nil {
		state.Transcript = *model.NewResponseInputText(*state.History.Text)
		return
	}
	state.Transcript = *model.NewResponseInputItems(state.History.Items...)
}

// recordOrigin indexes the transcript only. Never serialize host identity into a model request.
func (s *State) recordOrigin(start, count int, input, invocation string) {
	if count <= 0 {
		return
	}
	origin := storage.Origin{Start: s.transcriptBase.Count + start, Count: count, ExecutionID: s.ExecutionID, InputID: input, InvocationID: invocation}
	if input == "" {
		origin.RequestID = s.LastRequest.ID
		origin.Attempt = max(1, s.LastRequest.Attempt)
	}
	s.Origins = append(s.Origins, origin)
}
