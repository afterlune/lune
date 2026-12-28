package analysis

import (
	"strings"
	"testing"
)

func TestHandoffPromptContract(t *testing.T) {
	for _, tc := range []struct{ kind, prefix, instruction string }{
		{"review", "Review findings from independent session id:", "Address the confirmed findings that still apply. Recheck the relevant code and report the changes and validation results. Treat unverified items as questions, not defects."},
		{"diagnosis", "Independent diagnosis from session id:", "Use the observed facts and useful next steps that still apply to this task. Continue the work, verify any changes, and report what you did. Treat unresolved hypotheses as questions, not established facts."},
	} {
		if got := handoffText(tc.kind, "id", "report"); got != strings.Join([]string{tc.prefix, "report", tc.instruction}, "\n\n") {
			t.Fatal("unexpected handoff", tc.kind)
		}
	}
}
