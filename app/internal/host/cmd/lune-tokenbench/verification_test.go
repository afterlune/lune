package main

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/ext"
	"github.com/afterlune/lune/app/internal/host/model"
)

func TestClassifyLongVerificationGaps(t *testing.T) {
	runs := newTestRuns(longScenarios()[0])
	runs.submitted["e"] = "rev"
	runs.record("aborted", "test", "rev", testPassed)
	if got := runs.verificationGap("aborted", turnEvidence{}); got != "not_submitted" {
		t.Fatalf("test without a submission: %q", got)
	}
	if got := runs.verificationGap("paused", turnEvidence{}); got != "not_submitted" {
		t.Fatalf("no submission or test: %q", got)
	}
	// A zero exit from an unrelated or compound command cannot verify a submission.
	zero := 0
	d := turnEvidence{Commands: 1, LastExit: &zero}
	if got := runs.verificationGap("e", d); got != "no_standalone_test" {
		t.Fatalf("no standalone test: %q", got)
	}
	runs.record("e", "first", "old", testPassed)
	if got := runs.verificationGap("e", d); got != "different_revision" {
		t.Fatalf("stale test: %q", got)
	}
	runs.record("e", "second", "", testUnknown)
	if got := runs.verificationGap("e", d); got != "unconfirmed_revision_or_exit" {
		t.Fatalf("unknown result: %q", got)
	}
	d.Tests = []testStatus{testPassed}
	if got := runs.verificationGap("e", d); got != "later_edit" {
		t.Fatalf("later edit: %q", got)
	}
	d.Tests = append(d.Tests, testFailed)
	if got := runs.verificationGap("e", d); got != "submitted_test_failed" {
		t.Fatalf("failed test: %q", got)
	}
	d.Verified = true
	if got := runs.verificationGap("e", d); got != "" {
		t.Fatal(got)
	}
	if got := newTestRuns(overviewScenario()).verificationGap("e", turnEvidence{}); got != "" {
		t.Fatal("question graded as code")
	}
}

func TestRoutingTurnThreeRejectsPartialRuleChanges(t *testing.T) {
	tasks, err := selectedScenarios("routing")
	if err != nil {
		t.Fatal(err)
	}
	turn := tasks[0].Turns[2]
	// Different mistakes can pass the first two turns and fail the third.
	for _, tc := range []struct {
		got   string
		first int
	}{
		{"!ops/http\nhello\nindex\n!\n", 1},
		{"ops/http\nhello\nindex\nindex\n", 1},
		{"Ops/HTTP\nHello\nindex\nindex\n", 2},
		{"Ops/HTTP\nhello\nhome\nhome\n", 3},
		{"Ops/HTTP\nhello\nindex\n\n", 4},
		{strings.TrimSuffix(turn.Want, "\n"), 4},
		{turn.Want + "extra\n", 5},
		{turn.Want, 0},
	} {
		if got := firstMismatchLine(tc.got, turn.Want); got != tc.first {
			t.Fatalf("first mismatch %d want %d", got, tc.first)
		}
	}
}

func TestRoutingRevisionInSandbox(t *testing.T) {
	helper := os.Getenv("LUNE_TEST_SANDBOX")
	if helper == "" {
		t.Skip("requires a locally built Linux sandbox helper")
	}
	lab, err := checkRuntime(t.Context(), helper)
	if err != nil {
		t.Fatal(err)
	}
	e, err := lab.executor(t.TempDir(), "routing")
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := selectedScenarios("routing")
	if err != nil {
		t.Fatal(err)
	}
	task := tasks[0]
	if err := installFiles(e.workspace, task.Files); err != nil {
		t.Fatal(err)
	}
	// The preceding solution still passes the public test. A claimed
	// success and a green public test must not satisfy the new rule.
	for _, stage := range []int{1, 2} {
		if err := installFiles(e.workspace, map[string]string{"rules.go": task.Turns[stage].Solution}); err != nil {
			t.Fatal(err)
		}
		result, err := e.run(t.Context(), false, "go test ./...")
		if err != nil || result.ExitCode == nil || *result.ExitCode != 0 {
			t.Fatal("public test did not pass", err)
		}
		checks, err := lab.verify(t.Context(), e.workspace, task, 2)
		if err != nil || len(checks) != 2 || !checks[0].Passed {
			t.Fatal("missing independent verdict", err)
		}
		hidden := checks[1]
		if stage == 1 && (hidden.Passed || hidden.Failure != "output_mismatch" || hidden.MismatchLine != 1) {
			t.Fatal("stale route implementation accepted or misdiagnosed", hidden)
		}
		if stage == 2 && (!hidden.Passed || hidden.MismatchLine != 0) {
			t.Fatal("corrected route implementation rejected", hidden)
		}
		raw, err := json.Marshal(checks)
		if err != nil || strings.Contains(string(raw), "Ops/HTTP") {
			t.Fatal("verifier leaked private example")
		}
	}
}

func TestVerificationLeavesBudgetForLaterTurns(t *testing.T) {
	// The same remaining budget can pay for feedback on the last turn,
	// but cannot also sustain another edit and test cycle.
	saved := core.Session{
		SessionUsage:  core.UsageTotals{Total: 80000, Requests: 12, Measured: 12},
		UsageRequests: []core.UsageRecord{{Request: 12, ExecutionID: "e", Usage: core.Usage{TotalTokens: 7400}}},
	}
	if !verificationFits(saved, "e", 0) || verificationFits(saved, "e", 1) || verificationFits(saved, "stale", 0) {
		t.Fatal("incorrect remaining-turn forecast")
	}
	saved.SessionUsage.Total = caseBudget - 2*7400 - reservationMargin
	if !verificationFits(saved, "e", 0) {
		t.Fatal("exact fit rejected")
	}
	saved.SessionUsage.Total++
	if verificationFits(saved, "e", 0) {
		t.Fatal("accepted feedback without room for a final answer")
	}
	saved.SessionUsage.Total = 10000
	saved.SessionUsage.Measured--
	if verificationFits(saved, "e", 0) {
		t.Fatal("forecast trusted missing usage")
	}
}

func TestVerificationReusesSettledReservationMargin(t *testing.T) {
	// The first fee turn ended with a large read still in context.
	saved := core.Session{
		SessionUsage:  core.UsageTotals{Total: 41678, Requests: 11, Measured: 11},
		UsageRequests: []core.UsageRecord{{Request: 11, ExecutionID: "fee", Usage: core.Usage{TotalTokens: 6341}}},
	}
	if !verificationFits(saved, "fee", 2) {
		t.Fatal("repeated the temporary reservation margin for every future request")
	}
	saved.SessionUsage.Total = caseBudget - 8*6341 - reservationMargin + 1
	if verificationFits(saved, "fee", 2) {
		t.Fatal("forgot later turns or the last reservation")
	}
	saved.SessionUsage.Unconfirmed = 1
	saved.SessionUsage.Total = 41678
	if verificationFits(saved, "fee", 2) {
		t.Fatal("trusted unsettled requests")
	}
}

func TestVerificationReminderContract(t *testing.T) {
	const want = "No passing test is recorded for the current files in this turn. Review the latest changes against earlier requirements that still apply. Run go test ./... as a standalone command after the last edit. If it fails, inspect the output, correct the issue and rerun the test. If blocked, report what remains unverified."
	if verificationReminder != want {
		t.Fatal("unexpected developer message")
	}
	h := &verificationHook{}
	input := ext.FinalizeInput{SessionID: "s", ExecutionID: "e"}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := h.BeforeFinalize(ctx, input); err == nil {
		t.Fatal("ignored cancellation")
	}
	input.State = map[string]json.RawMessage{verificationKey: json.RawMessage("true")}
	if d, err := h.BeforeFinalize(t.Context(), input); err != nil || d.Action != ext.FinalizeAccept || d.DeveloperMessage != "" {
		t.Fatal("prompt repeated after a checkpoint")
	}
}

func TestVerificationCannotCreditAnUnchangedClaim(t *testing.T) {
	// This provider answers immediately even when reminded. With no
	// requested tool calls there must be no test execution or proof.
	task := longScenarios()[0]
	project := core.DefaultProjectConfig()
	project.Models.DefaultProfile = "offline"
	project.Models.Providers["offline"] = model.ProviderConfig{Protocol: model.ProtocolResponses}
	project.Models.Profiles["offline"] = model.ModelProfile{Provider: "offline", Model: "script", ContextWindow: 1000000}
	suite := longSuite{project: project, report: benchmarkReport{Profile: "offline", Provider: "offline"}}
	e := labExecutor{workspace: t.TempDir(), tests: newTestRuns(task)}
	if err := installFiles(e.workspace, task.Files); err != nil {
		t.Fatal(err)
	}
	trace := new(trialTrace)
	replay := &scenarioReplay{scenario: task, answer: "All checks passed."}
	host, err := suite.open(t.Context(), e, t.TempDir(), replay, trace)
	if err != nil {
		t.Fatal(err)
	}
	defer host.close()
	session, err := host.CreateSession(t.Context(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	if err := host.SetSessionSettings(t.Context(), session.ID, suite.settings(task)); err != nil {
		t.Fatal(err)
	}
	input, err := core.NewTaskInput(task.Turns[0].Task)
	if err != nil {
		t.Fatal(err)
	}
	var report caseReport
	turns := map[string]int{}
	for i := range 2 {
		report.Diagnostics = append(report.Diagnostics, turnEvidence{Turn: i + 1})
		trace.begin(&report.Diagnostics[i], task.Turns[0].Task)
		result, err := host.RunTask(t.Context(), core.TaskRequest{SessionID: session.ID, Input: input,
			NoInteractiveDecisions: true, Execution: core.ExecutionOptions{MaxSteps: 8, ModelMaxAttempts: 1}})
		if err != nil || result.Status != core.TaskCompleted || trace.turn.Main != 2 || !trace.turn.VerificationPrompted {
			t.Fatalf("turn %d: expected exactly one reminder, got %d requests, status %s, error %v", i+1, trace.turn.Main, result.Status, err)
		}
		turns[result.ExecutionID] = i + 1
		e.tests.submitted[result.ExecutionID] = e.tests.revision(e.workspace)
	}
	if err := collectEvents(t.Context(), host.Core, session.ID, &report, turns, e.tests); err != nil {
		t.Fatal(err)
	}
	if report.VerifiedTurns != 0 || report.ToolCalls != 0 || len(turns) != 2 {
		t.Fatal("a claim became verification or started an unrequested tool")
	}
	for _, d := range report.Diagnostics {
		if d.VerificationGap != "no_standalone_test" {
			t.Fatal("missing proof not reported")
		}
	}
}
