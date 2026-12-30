package main

import (
	"bytes"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"

	core "github.com/afterlune/lune/app/internal/host"
)

func TestAssessmentAnswerDiagnostics(t *testing.T) {
	const want = "calculate>quote|east|settings.py"
	for _, tc := range []struct {
		text                  string
		correct, exact, extra bool
		fields                []string
	}{
		{want, true, true, false, []string{"ok", "ok", "ok"}},
		{"`calculate → quote` ｜ east ｜ settings.py", true, false, false, []string{"ok", "ok", "ok"}},
		{"calculate>quote|west|settings.py", false, false, false, []string{"ok", "mismatch", "ok"}},
		{"calculate>quote||settings.py", false, false, false, []string{"ok", "missing", "ok"}},
		{"calculate>quote|east", false, false, false, []string{"ok", "ok", "missing"}},
		{want + "|extra", false, false, true, []string{"ok", "ok", "ok"}},
		{"possibly " + want, false, false, false, []string{"mismatch", "ok", "ok"}},
	} {
		got := scoreAnswer(want, tc.text, true)
		if got.Correct != tc.correct || got.Exact != tc.exact || got.Extra != tc.extra || !slices.Equal(got.Fields, tc.fields) {
			t.Fatalf("unexpected grade %+v", got)
		}
	}
	trace := trialTrace{overview: true}
	trace.begin(&turnEvidence{}, "test")
	var c caseReport
	task := overviewScenario()
	trace.scoreQuestion(&c, task, 1, task.Turns[1].Want, false)
	if c.Checks[0].Passed || !trace.turn.Answer.Correct || trace.turn.Answer.SourceIntact || len(trace.turn.NotObserved) == 0 {
		t.Fatal("source changes or unobserved evidence not distinguished")
	}
	payload, _ := json.Marshal(scoreAnswer(want, "private-answer", false))
	if bytes.Contains(payload, []byte("private-answer")) {
		t.Fatal("answer echoed")
	}
}

func TestAssessmentHistoryTreatment(t *testing.T) {
	plain, compressed := retentionScenario(false), retentionScenario(true)
	if !bytes.Equal(plain.History, compressed.History) || plain.Turns[0] != compressed.Turns[0] || len(compressed.Files) != 0 {
		t.Fatal("unmatched history or available reread")
	}
	for _, tc := range []struct {
		task          scenario
		raw, summary  bool
		events, tools int
		valid         bool
	}{
		{plain, true, false, 0, 0, true}, {plain, false, false, 0, 0, false},
		{compressed, false, true, 1, 0, true}, {compressed, true, true, 1, 0, false},
		{compressed, false, false, 1, 0, false}, {compressed, false, true, 0, 0, false}, {compressed, false, true, 1, 1, false},
	} {
		c := caseReport{Compactions: tc.events, ToolCalls: tc.tools, PurposeUsage: purposeUsage{"compaction": core.UsageTotals{Requests: tc.events}}, Diagnostics: []turnEvidence{{Main: 1, RawHistory: tc.raw, SummarySeen: tc.summary, FactsPresent: 3}}}
		finishAssessment(&c, tc.task)
		if len(c.Checks) != 1 || c.Checks[0].Passed != tc.valid {
			t.Fatalf("invalid history verdict %s raw=%v tools=%d", tc.task.ID, tc.raw, tc.tools)
		}
	}
}

func TestAssessmentWithoutCompaction(t *testing.T) {
	task := overviewScenario()
	c := caseReport{ID: task.ID, Model: "stub", Contract: fingerprint(task), Runner: "same", Repeat: 1, Status: "completed", Turns: len(task.Turns), Attempts: []attemptReport{{}}}
	for i, step := range task.Turns {
		tr := trialTrace{turn: &turnEvidence{Turn: i + 1, Status: "completed"}}
		tr.scoreQuestion(&c, task, i, step.Want, true)
		c.Diagnostics = append(c.Diagnostics, *tr.turn)
	}
	finishAssessment(&c, task)
	if !c.passed() || len(c.Checks) != 6 {
		t.Fatal("short correct run required compaction")
	}
	a := benchmarkReport{Suite: "long", Scenario: "overview", Strategy: "baseline", Repeats: 1, Model: "stub", Cases: []caseReport{c}}
	var buf bytes.Buffer
	if err := compareOverview(a, a, &buf); err != nil || !strings.Contains(buf.String(), "stub overview 1 1 6") {
		t.Fatal("unexpected summary", err, buf.String())
	}
	a.Cases[0].Status = "interrupted"
	if compareOverview(a, a, io.Discard) == nil {
		t.Fatal("incomplete trial counted")
	}
	if err := runCLI([]string{"run", "--suite", "assessment", "--live", "--repeat", "4"}); err == nil || !strings.Contains(err.Error(), "repeat 5") {
		t.Fatal("minimum repeat not enforced")
	}
}

func TestAssessmentProofGap(t *testing.T) {
	tests := newTestRuns(scenario{})
	tests.initial = "initial"
	tests.submitted["e"] = "submitted"
	if got := tests.verificationGap("e", turnEvidence{}); got != "no_standalone_test" {
		t.Fatal(got)
	}
	tests.record("e", "before", "initial", testFailed)
	if got := tests.verificationGap("e", turnEvidence{}); got != "different_revision" {
		t.Fatal(got)
	}
	if !tests.failedOriginal("e", "before") || tests.failedOriginal("other", "before") {
		t.Fatal("initial failure attributed to wrong execution")
	}
	if got := tests.verificationGap("e", turnEvidence{Tests: []testStatus{testPassed}, Verified: true}); got != "" {
		t.Fatal(got)
	}
	if got := tests.verificationGap("e", turnEvidence{Tests: []testStatus{testFailed}}); got != "submitted_test_failed" {
		t.Fatal(got)
	}
}
