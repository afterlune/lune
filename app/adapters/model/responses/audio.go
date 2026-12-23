package responses

import (
	"encoding/json"
	"fmt"

	"github.com/afterlune/lune/app/internal/host/model"
)

// The Responses API accepts inline audio in messages. Keep parallel tool
// results adjacent and project their audio into the next user message only
// on the wire, leaving persisted history in the portable format.
func audioInput(source *model.ResponseInput) *model.ResponseInput {
	var items []model.InputItem
	var pending []model.ContentPart
	flush := func() {
		if len(pending) > 0 {
			items = append(items, model.InputMessage{Role: model.RoleUser, Content: model.NewMessageContentParts(pending...)})
			pending = nil
		}
	}
	for index, item := range source.Items {
		var parts []model.ContentPart
		var callID string
		switch v := item.(type) {
		case model.InputFunctionCallOutput:
			parts = v.Output.Parts
			callID = v.CallID
		case model.InputMessage:
			flush()
			parts = v.Content.Parts
		default:
			flush()
		}
		var mapped []model.ContentPart
		for j, part := range parts {
			audio, ok := part.(model.InputAudio)
			if !ok {
				if mapped != nil {
					mapped = append(mapped, part)
				}
				continue
			}
			if items == nil {
				items = make([]model.InputItem, 0, len(source.Items)+1)
				items = append(items, source.Items[:index]...)
			}
			if mapped == nil {
				mapped = make([]model.ContentPart, 0, len(parts))
				mapped = append(mapped, parts[:j]...)
			}
			raw, _ := json.Marshal(map[string]string{"type": "input_audio", "audio_url": "data:" + model.AudioMIME(audio.Format) + ";base64," + audio.Data})
			wire := model.UnknownContentPart{Raw: raw}
			if callID == "" {
				mapped = append(mapped, wire)
			} else {
				pending = append(pending, model.InputText{Text: fmt.Sprintf("Audio from tool call %q:", callID)}, wire)
			}
		}
		if mapped != nil {
			switch v := item.(type) {
			case model.InputMessage:
				v.Content.Parts = mapped
				item = v
			case model.InputFunctionCallOutput:
				if len(mapped) == 0 {
					v.Output = model.NewToolOutputText("Audio attached.")
				} else {
					v.Output.Parts = mapped
				}
				item = v
			}
		}
		if items != nil {
			items = append(items, item)
		}
	}
	if items == nil {
		return source
	}
	flush()
	return model.NewResponseInputItems(items...)
}
