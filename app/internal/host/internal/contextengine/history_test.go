package contextengine

import (
	"testing"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
)

func TestForModelPreservesOnlyPortableItems(t *testing.T) {
	result := model.InputFunctionCallOutput{CallID: "a", Output: model.NewToolOutputText("evidence")}
	notice := model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText("notice")}
	reply := model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText("reply")}
	partial := model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText("partial"), DisplayOnly: true}
	src := model.NewResponseInputItems(result, notice, reply, partial)
	got := ForModel(src, []storage.Origin{{Start: 0, Count: 2, InvocationID: "call"}, {Start: 2, Count: 1, RequestID: "model"}})
	if len(src.Items) != 4 || len(got.Items) != 2 || got.Items[0].(model.InputFunctionCallOutput).CallID != "a" || *got.Items[1].(model.InputMessage).Content.Text != "reply" {
		t.Fatal(got)
	}
	if ForModel(got, nil) != got {
		t.Fatal("portable context was rewritten")
	}
}
