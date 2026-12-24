package plan

import (
	"context"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/internal/host/ext"
)

func TestPlanModeInstructionsIncludePlanFormat(t *testing.T) {
	for _, expected := range []string{
		"Mode: Plan",
		"non-mutating inspection",
		"Do not implement changes",
		"material decisions",
		"<proposed_plan>...</proposed_plan>",
	} {
		if !strings.Contains(ModeInstructions, expected) {
			t.Fatalf("ModeInstructions missing %q", expected)
		}
	}
	inactive := Contributor{}
	if contrib, err := inactive.ContributeContext(context.Background(), ext.ContextRequest{SessionID: "s1"}); err != nil || contrib.RuntimeSection != "" {
		t.Fatalf("inactive contrib = %#v err=%v", contrib, err)
	}
	if strings.Contains(ModeInstructions, "ask_user") || strings.Contains(ModeInstructions, "1-3") {
		t.Fatal("plan assumes an available question tool or numeric preference")
	}
	active := Contributor{}
	interactive, err := active.ContributeContext(t.Context(), ext.ContextRequest{State: TurnExtensions(true), VisibleTools: []string{"ask_user"}})
	if err != nil || !strings.Contains(interactive.RuntimeSection, "Use ask_user") {
		t.Fatal("missing interactive clarification guidance")
	}
	contrib, err := active.ContributeContext(context.Background(), ext.ContextRequest{SessionID: "s1", State: TurnExtensions(true)})
	if err != nil || contrib.RuntimeSection != ModeInstructions {
		t.Fatalf("active contrib = %#v err=%v", contrib, err)
	}
}
