package plan

import (
	"encoding/json"
	"testing"

	publicmodel "github.com/afterlune/lune/core/model"
)

func TestExtractProposedPlan(t *testing.T) {
	wrap := func(text string) json.RawMessage {
		resp := publicmodel.ModelResponse{
			Status: "completed",
			Output: []publicmodel.ResponseOutputItem{
				publicmodel.OutputMessage{
					Role:    publicmodel.RoleAssistant,
					Content: []publicmodel.OutputContentPart{publicmodel.OutputText{Text: text}},
				},
			},
		}
		data, err := json.Marshal(resp)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}

	got := Extract(wrap("Intro\n<proposed_plan>\n1. Inspect\n2. Change\n</proposed_plan>\nDone."))
	if got == nil || got.Text != "1. Inspect\n2. Change" {
		t.Fatalf("Extract canonical = %#v", got)
	}

	compat := Extract(wrap("<proposed_plan>Compat plan<proposed_plan_end/>"))
	if compat == nil || compat.Text != "Compat plan" {
		t.Fatalf("Extract compat = %#v", compat)
	}

	codeMention := Extract(wrap("Use `<proposed_plan>` in docs.\n<proposed_plan>\nReal plan\n</proposed_plan>"))
	if codeMention == nil || codeMention.Text != "Real plan" {
		t.Fatalf("Extract with code span = %#v", codeMention)
	}

	if dup := Extract(wrap("<proposed_plan>a</proposed_plan><proposed_plan>b</proposed_plan>")); dup != nil {
		t.Fatalf("expected nil for duplicate plan blocks, got %#v", dup)
	}
	if empty := Extract(wrap("<proposed_plan>   </proposed_plan>")); empty != nil {
		t.Fatalf("expected nil for empty plan block, got %#v", empty)
	}
}
