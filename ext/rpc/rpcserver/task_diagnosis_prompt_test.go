package rpcserver

import (
	"strings"
	"testing"
)

func TestDiagnosisUsesNeutralEvidenceBoundary(t *testing.T) {
	prompt := taskDiagnosisPrompt([]byte("TASK_DIAGNOSIS_EVIDENCE"), "session-id", "run-id")
	if strings.Contains(strings.ToLower(prompt), "lune") || !strings.Contains(prompt, "BEGIN TASK_DIAGNOSIS_EVIDENCE_") ||
		!strings.Contains(prompt, "END TASK_DIAGNOSIS_EVIDENCE_") || !strings.Contains(prompt, "read-only") {
		t.Fatalf("unexpected diagnosis prompt: %s", prompt)
	}
}
