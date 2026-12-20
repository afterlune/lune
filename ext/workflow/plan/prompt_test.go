package plan

import (
	"context"
	"strings"
	"testing"

	"github.com/afterlune/lune/core/ext"
)

func TestPlanModeInstructionsIncludePlanFormat(t *testing.T) {
	for _, expected := range []string{
		"Mode: Plan",
		"ask_user",
		"plain text",
		"vague, ambiguous, or conflicts",
		"new decision, tradeoff, risk, or requirement",
		"<proposed_plan>...</proposed_plan>",
		`Do not ask "should I proceed?"`,
	} {
		if !strings.Contains(ModeInstructions, expected) {
			t.Fatalf("ModeInstructions missing %q", expected)
		}
	}
	inactive := Contributor{IsPlanMode: func(string) bool { return false }}
	if contrib, err := inactive.ContributeContext(context.Background(), ext.ContextRequest{SessionID: "s1"}); err != nil || contrib.RuntimeSection != "" {
		t.Fatalf("inactive contrib = %#v err=%v", contrib, err)
	}
	active := Contributor{IsPlanMode: func(string) bool { return true }}
	contrib, err := active.ContributeContext(context.Background(), ext.ContextRequest{SessionID: "s1"})
	if err != nil || contrib.RuntimeSection != ModeInstructions {
		t.Fatalf("active contrib = %#v err=%v", contrib, err)
	}
}
