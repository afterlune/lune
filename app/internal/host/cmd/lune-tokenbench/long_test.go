package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afterlune/lune/app/internal/filelock"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
)

func TestBenchmarkJournalDoesNotRollAt200(t *testing.T) {
	s := cacheSample(230, 100, 40)
	s.Requests[139].MaxOutputTokens = 37
	s.Totals.CacheInput = s.Totals.Input
	var c caseReport
	c.Model, c.Provider = "actual", "host"
	for i := range s.Requests {
		r := &s.Requests[i]
		r.ExecutionID = "a"
		if i >= 100 {
			r.ExecutionID = "b"
		}
		r.RequestID = fmt.Sprint(i%100, "-", i/100)
		r.Usage.TotalTokens = 110
		r.Usage.OutputTokens = 10
		r.Usage.OutputTokensDetails.ReasoningTokens = 2
	}
	s.Totals.Reasoning = 230 * 2
	s.Totals.Total = 230 * 110
	s.Totals.Output = 230 * 10
	s.Requests[130].Purpose = core.UsagePurposeCompaction
	s.Requests[131].RequestChanges = []string{"after_compaction"}
	s.Requests[138].Failed = true
	s.Requests[139].RequestID = s.Requests[138].RequestID
	s.Requests[139].RequestAttempt = 2
	turns := map[string]int{"a": 1, "b": 2}
	for range 2 {
		if err := c.observeJournal(s, turns); err != nil {
			t.Fatal(err)
		}
		if c.PurposeUsage["main"].Reasoning != 229*2 || c.PurposeUsage["compaction"].Reasoning != 2 {
			t.Fatal("per-purpose reasoning tokens disagree with the journal")
		}
		if !c.CacheMeasured || c.RequestCount != 230 || c.Usage.Total != 230*110 || c.PurposeUsage["main"].Requests != 229 || len(c.Attempts) != 230 || c.Attempts[131].Phase != "after-compaction" || c.Attempts[139].OutputLimit != 37 {
			t.Fatal("journal was truncated or double counted")
		}
	}
	s.Totals.Reasoning--
	if err := c.observeJournal(s, turns); err == nil {
		t.Fatal("accepted inconsistent reasoning usage")
	}
	s.Totals.Reasoning++
	s.Requests[139].RequestAttempt = 1
	if err := c.observeJournal(s, turns); err == nil {
		t.Fatal("accepted duplicate attempt")
	}
}

func TestLongReportRestart(t *testing.T) {
	r := benchmarkReport{Version: reportVersion, Suite: "long", Strategy: "baseline", Repeats: 1, Contract: "fixture"}
	s := longSuite{report: r}
	path := filepath.Join(t.TempDir(), "report.json")
	task := longScenarios()[0]
	r.Cases = []caseReport{{ID: task.ID, Repeat: 1, Contract: fingerprint(task), Status: "interrupted"}}
	if err := saveReport(path, r); err != nil {
		t.Fatal(err)
	}
	if s.prepareReport(path, false) == nil {
		t.Fatal("overwrote a report without asking for resume")
	}
	if err := s.prepareReport(path, true); err != nil {
		t.Fatal(err)
	}
	if err := s.runNext(t.Context(), path, task, 1); err != nil || len(s.report.Cases) != 1 || s.report.Cases[0].Status != "interrupted" {
		t.Fatal("replayed a potentially billed sample")
	}
	for _, modify := range []func(*benchmarkReport){
		func(r *benchmarkReport) { r.Contract = "changed" }, func(r *benchmarkReport) { r.Live = true }, func(r *benchmarkReport) { r.Strategy = "other" },
		func(r *benchmarkReport) { r.Reasoning = "high" }, func(r *benchmarkReport) { r.TokenBudget++ },
	} {
		other := longSuite{report: r}
		modify(&other.report)
		if err := other.prepareReport(path, true); err == nil {
			t.Fatal("mixed benchmark identities")
		}
	}
	r.Cases[0].Status = "completed"
	if err := saveReport(path, r); err != nil {
		t.Fatal(err)
	}
	saved, err := readReport(path)
	if err != nil || len(saved.Cases) != 1 || saved.Cases[0].Status != "completed" {
		t.Fatal("published report was not replaced", err)
	}
}

func TestResumeRequiresWholePlan(t *testing.T) {
	path := filepath.Join(t.TempDir(), "live.json")
	s := longSuite{report: benchmarkReport{Version: reportVersion, Suite: "long", Paired: true, Strategy: "baseline", Live: true, Repeats: 4, CreatedAt: time.Now().UTC(), Contract: "frozen"}}
	if err := s.execute(t.Context(), path, true); !os.IsNotExist(err) {
		t.Fatal("resumed without existing report", err)
	}
	if err := saveReport(path, s.report); err != nil {
		t.Fatal(err)
	}
	if err := s.execute(t.Context(), path, true); !os.IsNotExist(err) {
		t.Fatal("resumed without sibling report", err)
	}
	for _, pruneFirst := range []bool{false, true} {
		a, b := s.report, s.report
		a.PruneFirst, b.PruneFirst = pruneFirst, pruneFirst
		b.Strategy = "prune"
		for i := 0; i < 48; i++ {
			if err := checkPairPrefix(a, b, 6); err != nil {
				t.Fatal(i, err)
			}
			first := (i/12+i/2%6+i%2)%2 == 1
			if first != pruneFirst {
				b.Cases = append(b.Cases, caseReport{})
			} else {
				a.Cases = append(a.Cases, caseReport{})
			}
			if i%2 == 0 {
				x, y := a, b
				x.Cases, y.Cases = b.Cases, a.Cases
				if checkPairPrefix(x, y, 6) == nil {
					t.Fatal("wrong arm admitted", i)
				}
			}
		}
		b.Cases = b.Cases[:21]
		if checkPairPrefix(a, b, 6) == nil {
			t.Fatal("lost slots admitted")
		}
		a.Cases = a.Cases[:21]
		b.CreatedAt = b.CreatedAt.Add(time.Second)
		if checkPairPrefix(a, b, 6) == nil {
			t.Fatal("mixed runs admitted")
		}
	}
}

func TestCommandEvidenceRequiresVerificationAfterEdits(t *testing.T) {
	runs := newTestRuns(scenario{})
	for _, id := range []string{"first", "second"} {
		runs.submitted[id] = "rev"
		runs.record(id, "test", "rev", testPassed)
	}
	e := commandEvidence{tests: runs, failed: map[[2]string]bool{}, verified: map[string]bool{}}
	var c caseReport
	var d turnEvidence
	ok, failed := 0, 1
	command := func(id string, exit *int) core.Event {
		return core.Event{ExecutionID: id, Tool: core.ToolCall{Name: "command", InvocationID: "test"}, CommandExitCode: exit}
	}
	e.observe(&c, &d, command("first", &ok))
	e.observe(&c, &d, command("second", &ok))
	e.observe(&c, &d, core.Event{ExecutionID: "second", Tool: core.ToolCall{Name: "edit_file"}})
	if !e.verified["first"] || e.verified["second"] {
		t.Fatal("pre-edit result credited to a changed revision")
	}
	replay := command("second", &ok)
	replay.Tool.Recovered = true
	e.observe(&c, &d, replay)
	if e.verified["second"] || c.Commands != 2 {
		t.Fatal("replayed receipt double counted")
	}
	for _, exit := range []*int{&failed, nil} {
		e.observe(&c, &d, command("second", &ok))
		e.observe(&c, &d, command("second", exit))
		if e.verified["second"] {
			t.Fatal("failed or unconfirmed final command accepted")
		}
	}
	e.observe(&c, &d, command("second", &ok))
	if len(e.verified) != 2 || c.ToolFailures != 2 || c.ToolRetries != 2 || d.ToolFailures != 2 || d.ToolRetries != 2 || d.SuccessfulRetries != 2 || d.FailedCommands != 2 || d.LastExit == nil || *d.LastExit != 0 {
		t.Fatal("incorrect retry evidence")
	}
}

func localAnswerSuite(t *testing.T, cost func() int64) longSuite {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		total := cost()
		response := model.ModelResponse{Status: "completed", Usage: model.ResponseUsage{InputTokens: total - 10, OutputTokens: 10, TotalTokens: total},
			Output: []model.ResponseOutputItem{model.OutputMessage{Role: model.RoleAssistant, Content: []model.OutputContentPart{model.OutputText{Text: "Done."}}}}}
		encoded, _ := json.Marshal(response)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":%s}\n\n", encoded)
	}))
	t.Cleanup(server.Close)
	project := core.DefaultProjectConfig()
	project.Models.DefaultProfile = "test"
	project.Models.Profiles["test"] = model.ModelProfile{Provider: "test", Model: "demo", ContextWindow: 1000000}
	project.Models.Providers["test"] = model.ProviderConfig{Protocol: model.ProtocolResponses, BaseURL: server.URL, APIKey: rand.Text()}
	return longSuite{project: project, report: benchmarkReport{Live: true, Profile: "test", Provider: "test"}}
}

func TestEarlySummaryLeavesWarmMainRequest(t *testing.T) {
	var calls atomic.Int32
	s := localAnswerSuite(t, func() int64 { calls.Add(1); return 6010 })
	tasks, err := selectedScenarios("routing")
	if err != nil {
		t.Fatal(err)
	}
	task := tasks[0]
	ctx := t.Context()
	trace := &trialTrace{live: true}
	host, err := s.open(ctx, labExecutor{workspace: t.TempDir()}, t.TempDir(), &scenarioReplay{scenario: task}, trace)
	if err != nil {
		t.Fatal(err)
	}
	defer host.close()
	session, err := host.CreateSession(ctx, json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	if err := host.SetSessionSettings(ctx, session.ID, s.settings(task)); err != nil {
		t.Fatal(err)
	}
	for i, text := range []string{strings.Repeat("x", 15500), "Continue."} {
		input, err := core.NewTaskInput(text)
		if err != nil {
			t.Fatal(err)
		}
		trace.begin(&turnEvidence{Turn: i + 1}, text)
		limit := int64(caseBudget)
		if i == 1 {
			limit = 12000
		}
		result, err := host.RunTask(ctx, core.TaskRequest{SessionID: session.ID, Input: input, NoInteractiveDecisions: true,
			Execution: core.ExecutionOptions{TokenBudget: limit, ModelMaxAttempts: 1}})
		if err != nil || result.Status != core.TaskCompleted || trace.turn.Main != 1 || calls.Load() != int32(i+1) {
			t.Fatalf("turn %d status=%s calls=%d main=%d reason=%s err=%v", i+1, result.Status, calls.Load(), trace.turn.Main, result.BudgetReason, err)
		}
	}
	events, err := host.RuntimeEventsAfter(ctx, session.ID, 0, 128)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range events {
		var event core.Event
		if err := json.Unmarshal(row.Payload, &event); err != nil {
			t.Fatal(err)
		}
		if d := event.Compaction; d != nil && d.Stage == "skipped" && d.BeforeTokens >= 6000 {
			return
		}
	}
	t.Fatal("expected a deferred automatic summary")
}

func TestLiveReminderUsesCommittedSessionCost(t *testing.T) {
	var cost atomic.Int64
	var calls atomic.Int32
	s := localAnswerSuite(t, func() int64 { calls.Add(1); return cost.Load() })
	task := longScenarios()[0]
	e := labExecutor{workspace: t.TempDir(), tests: newTestRuns(task)}
	if err := installFiles(e.workspace, task.Files); err != nil {
		t.Fatal(err)
	}
	trace := &trialTrace{live: true}
	host, err := s.open(t.Context(), e, t.TempDir(), &scenarioReplay{scenario: task}, trace)
	if err != nil {
		t.Fatal(err)
	}
	defer host.close()
	input, err := core.NewTaskInput(task.Turns[0].Task)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		cost      int64
		wantCalls int32
	}{{12000, 1}, {10500, 2}} {
		cost.Store(tc.cost)
		calls.Store(0)
		session, err := host.CreateSession(t.Context(), json.RawMessage("null"))
		if err != nil {
			t.Fatal(err)
		}
		trace.begin(&turnEvidence{Turn: 1}, task.Turns[0].Task)
		result, err := host.RunTask(t.Context(), core.TaskRequest{SessionID: session.ID, Input: input,
			Execution: core.ExecutionOptions{TokenBudget: caseBudget, ModelMaxAttempts: 1}})
		if err != nil || result.Status != core.TaskCompleted || calls.Load() != tc.wantCalls ||
			trace.turn.ReminderSkipped != (tc.wantCalls == 1) || trace.turn.VerificationPrompted != (tc.wantCalls == 2) {
			t.Fatalf("cost=%d status=%s calls=%d err=%v", tc.cost, result.Status, calls.Load(), err)
		}
	}
}

func TestLongLiveAdapterWithLocalServer(t *testing.T) {
	helper := os.Getenv("LUNE_TEST_SANDBOX")
	if helper == "" {
		t.Skip("requires a locally built Linux sandbox helper")
	}
	sc := longScenarios()[0]
	script := &scenarioReplay{scenario: sc}
	script.begin(0)
	var held *model.ModelResponse
	var reminders int
	var mu sync.Mutex
	var requests int
	canary := rand.Text()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var req model.ModelRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		ids := map[string]bool{}
		for _, item := range req.Input.Items {
			if c, ok := item.(model.InputFunctionCall); ok {
				if ids[c.CallID] {
					t.Error("duplicate ID in serialized replay")
				}
				ids[c.CallID] = true
			}
		}
		body, _ := json.Marshal(req)
		if strings.Contains(string(body), canary) || strings.Contains(string(body), "@transform") {
			t.Error("host settings or hidden verifier sent to model")
		}
		if req.MaxOutputTokens == nil || *req.MaxOutputTokens > caseBudget-int64(110*requests) {
			t.Error("scenario spending limit was reset")
		}
		requests++
		var response *model.ModelResponse
		if held != nil {
			last, _ := json.Marshal(req.Input.Items[len(req.Input.Items)-1])
			if !strings.Contains(string(last), verificationReminder) {
				t.Error("missing verification feedback")
			}
			reminders++
			response, held = held, nil
		} else {
			var err error
			response, err = script.CreateResponse(r.Context(), req, model.ModelProfile{})
			if err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			// Twice claim completion before testing. Turn two already has
			// proof and must never receive a redundant correction.
			if call, ok := response.Output[0].(model.OutputFunctionCall); ok && call.Name == "command" && script.turn != 1 {
				held = response
				response = &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{model.OutputMessage{Role: model.RoleAssistant, Content: []model.OutputContentPart{model.OutputText{Text: "Done."}}}}}
			} else if _, done := response.Output[0].(model.OutputMessage); done && script.turn+1 < len(sc.Turns) {
				script.begin(script.turn + 1)
			}
		}
		response.Usage = model.ResponseUsage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110, InputTokensDetails: model.TokenInputDetails{CacheReported: true}}
		encoded, _ := json.Marshal(response)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":%s}\n\n", encoded)
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "config.json")
	raw := fmt.Sprintf(`{"models":{"providers":{"test":{"baseURL":%q,"protocol":"responses","apiKey":%q}},"profiles":{"p":{"provider":"test","model":"demo","contextWindow":1000000}},"defaultProfile":"p"},"runtime":{},"extensions":{"unknown":%q},"ui":%q}`, server.URL, canary, canary, canary)
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := newLongSuite(t.Context(), longOptions{live: true, config: path, profile: "p", helper: helper, repeat: 1, scenario: sc.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.runNext(t.Context(), filepath.Join(t.TempDir(), "local.json"), sc, 1); err != nil {
		t.Fatal(err)
	}
	got := s.report.Cases[0]
	mu.Lock()
	defer mu.Unlock()
	if reminders != 2 || held != nil || len(got.Diagnostics) != 3 || !got.Diagnostics[0].VerificationPrompted || got.Diagnostics[1].VerificationPrompted || !got.Diagnostics[2].VerificationPrompted {
		t.Errorf("incorrect feedback on early final answers: %d reminders, %d turns", reminders, got.Turns)
	}
	if !got.Measured || !got.CacheMeasured || failedCheck(got.Checks) || got.Status != "completed" || got.Usage.Total != int64(110*requests) || got.Turns != 3 || got.CommandsOK != 3 || !got.Attempts[1].Prefix.Compared {
		t.Fatalf("status=%s err=%s turns=%d requests=%d measured=%v cache=%v commands=%d", got.Status, got.ErrorType, got.Turns, requests, got.Measured, got.CacheMeasured, got.CommandsOK)
	}
	report, _ := json.Marshal(got)
	if strings.Contains(string(report), canary) || strings.Contains(string(report), "rules.go") {
		t.Fatal("private sample content leaked")
	}
}

func TestLongReportExclusiveOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "set.json")
	lock, err := filelock.AcquireFileLock(path + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := (longSuite{}).execute(t.Context(), path, true); !errors.Is(err, filelock.ErrFileLockInUse) {
		t.Fatal("concurrent report execution", err)
	}
}

func TestLongCLIRequiresExplicitScope(t *testing.T) {
	for _, args := range [][]string{
		{"run", "--live"},
		{"run", "--suite", "long", "--live"},
		{"run", "--suite", "long", "--profile", "p"},
		{"run", "--suite", "long", "--config", "unused"},
		{"run", "--suite", "long", "--cases", "project", "--live", "--config", "unused"},
		{"run", "--suite", "other"},
		{"run", "--resume"},
		{"run", "--scenario", "rate-revision"},
		{"run", "--suite", "long", "--scenario", "invalid"},
		{"run", "--suite", "long", "--paired", "--prune-first"},
		{"run", "--suite", "long", "--scenario", "rate-revision", "--prune-first"},
		{"run", "--suite", "long", "--live", "--auth", "chatgpt", "--oauth-helper", "helper"},
		{"run", "--suite", "long", "--paired", "--live", "--auth", "chatgpt", "--oauth-helper", "helper", "--config", "unused"},
		{"run", "--suite", "long", "--paired", "--live", "--auth", "chatgpt", "--oauth-helper", "helper", "--profile", "unused"},
		{"run", "--suite", "long", "--paired", "--auth", "chatgpt", "--oauth-helper", "helper"},
		{"run", "--suite", "long", "--scenario", "rate-revision", "--live", "--auth", "chatgpt"},
		{"run", "--suite", "long", "--scenario", "rate-revision", "--live", "--auth", "chatgpt", "--oauth-helper", "helper", "--config", "unused"},
		{"run", "--suite", "long", "--scenario", "rate-revision", "--live", "--auth", "chatgpt", "--oauth-helper", "helper", "--profile", "unused"},
		{"run", "--suite", "long", "--scenario", "rate-revision", "--live", "--auth", "other", "--oauth-helper", "helper"},
		{"run", "--suite", "long", "--scenario", "rate-revision", "--oauth-helper", "helper"},
	} {
		if err := runCLI(args); err == nil {
			t.Fatal(args)
		}
	}
}

func TestBenchmarkIdentityIsExplicitAndIsolated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	const env = "LUNE_TEST_BENCH_PROVIDER"
	key := rand.Text()
	t.Setenv(env, key)
	write := func(credential string) {
		t.Helper()
		config := fmt.Sprintf(`{"models":{"providers":{"selected":{"protocol":"responses","baseURL":"https://example.invalid",%s},"other":{"apiKeyEnv":"UNRELATED_MISSING"}},"profiles":{"profile":{"provider":"selected","model":"mock"}},"defaultProfile":"profile"},"runtime":{"contextWindow":22222},"extensions":{"private":{}}}`, credential)
		if err := os.WriteFile(path, []byte(config), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(fmt.Sprintf(`"apiKeyEnv":%q`, env))
	cfg, err := benchmarkProject(path, "")
	if err != nil || len(cfg.Models.Providers) != 1 || len(cfg.Extensions) != 0 || cfg.Runtime.ContextWindow != 22222 || cfg.Models.Providers["selected"].APIKey != key {
		t.Fatal("benchmark projected the wrong configuration", err)
	}
	if b, err := os.ReadFile(path); err != nil || strings.Contains(string(b), key) {
		t.Fatal("benchmark wrote the resolved key")
	}
	for _, credential := range []string{fmt.Sprintf(`"apiKeyEnv":%q,"apiKey":%q`, env, key), `"apiKeyEncrypted":"unavailable"`, `"apiKeyKeyringRef":"unavailable"`, `"apiKeyEnv":null`} {
		write(credential)
		if _, err := benchmarkProject(path, "profile"); err == nil || strings.Contains(err.Error(), key) {
			t.Fatal("accepted unavailable binding or disclosed key")
		}
	}
	t.Setenv(env, "")
	write(fmt.Sprintf(`"apiKeyEnv":%q`, env))
	if _, err := benchmarkProject(path, "profile"); err == nil {
		t.Fatal("missing key fell back to another identity")
	}
}

func TestSelectedPairStopsOnProviderFailure(t *testing.T) {
	helper := os.Getenv("LUNE_TEST_SANDBOX")
	if helper == "" {
		t.Skip("requires a locally built Linux sandbox helper")
	}
	for _, tt := range []struct {
		status  int
		failure string
	}{
		{401, "authentication"}, {429, "rate_limit"}, {200, "unverified_or_exhausted_budget"},
	} {
		t.Run(tt.failure, func(t *testing.T) {
			var requests atomic.Int32
			private := rand.Text()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if tt.status != 200 {
					w.WriteHeader(tt.status)
					fmt.Fprintf(w, `{"error":{"message":%q}}`, private)
					return
				}
				body := fmt.Sprintf(`{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":%q}]}]}`, private)
				if r.Header.Get("Accept") == "text/event-stream" {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":%s}\n\n", body)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, body)
			}))
			defer server.Close()
			dir := t.TempDir()
			path := filepath.Join(dir, "config.json")
			cfg := fmt.Sprintf(`{"models":{"providers":{"local":{"baseURL":%q,"protocol":"responses","apiKey":%q}},"profiles":{"p":{"provider":"local","model":"fixture","contextWindow":1000000}},"defaultProfile":"p"}}`, server.URL, private)
			if err := os.WriteFile(path, []byte(cfg), 0600); err != nil {
				t.Fatal(err)
			}
			s, err := newLongSuite(t.Context(), longOptions{live: true, paired: true, config: path, profile: "p", repeat: 1, helper: helper, scenario: "rate-revision"})
			if err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(dir, "pair.json")
			if err := s.execute(t.Context(), out, false); err == nil {
				t.Fatal("did not stop on provider failure")
			} else if !strings.Contains(err.Error(), "live run stopped") {
				t.Fatal(strings.ReplaceAll(err.Error(), private, "[redacted]"))
			}
			report, err := readReport(out)
			if err != nil || len(report.Cases) != 1 {
				t.Fatal("failed attempt was not saved", err)
			}
			c := report.Cases[0]
			if c.ErrorType != tt.failure || !c.stopLive() || c.Measured || c.RequestCount != 1 || c.Turns != 1 || (tt.status != 200 && c.HTTPStatus != tt.status) {
				t.Fatalf("failure=%s status=%s http=%d measured=%v requests=%d turns=%d", c.ErrorType, c.Status, c.HTTPStatus, c.Measured, c.RequestCount, c.Turns)
			}
			raw, _ := json.Marshal(report)
			if strings.Contains(string(raw), private) {
				t.Fatal("provider payload leaked")
			}
			if err := s.execute(t.Context(), out, true); err == nil || requests.Load() != 1 {
				t.Fatal("repeated a potentially billed request")
			}
			if init, err := readReport(filepath.Join(dir, "pair.candidate.json")); err != nil || len(init.Cases) != 0 {
				t.Fatal("second run started")
			}
		})
	}
}

func TestVerificationBindsCommandToSubmittedRevision(t *testing.T) {
	for _, cmd := range []string{"ls", "pwd", "go test ./... | cat", "echo go test ./...", "go test ./... || true", "go test ./...\ntrue"} {
		if verificationCommand(cmd) {
			t.Fatalf("accepted %q", cmd)
		}
	}
	if !verificationCommand("go test ./...") || !verificationCommand("go test -count=1 ./...") {
		t.Fatal("test not recognized")
	}
	task := longScenarios()[0]
	root := t.TempDir()
	if err := installFiles(root, task.Files); err != nil {
		t.Fatal(err)
	}
	tests := newTestRuns(task)
	first := tests.revision(root)
	if first == "" {
		t.Fatal("no revision")
	}
	tests.record("x", "test", first, testPassed)
	tests.submitted["x"] = first
	tests.submitted["y"] = first
	_, other := tests.forSubmission("y", "test")
	_, unrelated := tests.forSubmission("x", "pwd")
	if status, ok := tests.forSubmission("x", "test"); !ok || status != testPassed || other || unrelated {
		t.Fatal("evidence crossed an invocation or execution")
	}
	if err := os.WriteFile(filepath.Join(root, "rules.go"), []byte("package main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	tests.submitted["x"] = tests.revision(root)
	if _, ok := tests.forSubmission("x", "test"); ok {
		t.Fatal("stale revision was accepted")
	}
	evidence := commandEvidence{tests: tests, failed: map[[2]string]bool{}, verified: map[string]bool{}}
	var c caseReport
	exit := 0
	for _, id := range []string{"test", "pwd", "ls"} {
		evidence.observe(&c, nil, core.Event{ExecutionID: "x", Tool: core.ToolCall{Name: "command", InvocationID: id}, CommandExitCode: &exit})
	}
	if len(evidence.verified) != 0 || c.CommandsOK != 3 {
		t.Fatal("successful commands conflated with verification")
	}
}

func TestUnrelatedFailurePreservesVerification(t *testing.T) {
	tests := newTestRuns(scenario{})
	tests.submitted["turn"] = "final"
	tests.record("turn", "test", "final", testPassed)
	evidence := commandEvidence{tests: tests, failed: map[[2]string]bool{}, verified: map[string]bool{}}
	var c caseReport
	for code, id := range []string{"test", "grep-no-match"} {
		evidence.observe(&c, nil, core.Event{ExecutionID: "turn", Tool: core.ToolCall{Name: "command", InvocationID: id}, CommandExitCode: &code})
	}
	if !evidence.verified["turn"] || c.ToolFailures != 1 || c.CommandsOK != 1 {
		t.Fatal("unrelated command invalidated the test or was not counted")
	}
}

func TestLastVerificationForSubmittedRevision(t *testing.T) {
	runs := newTestRuns(scenario{})
	runs.submitted["e"] = "final"
	e := commandEvidence{tests: runs, failed: map[[2]string]bool{}, verified: map[string]bool{}}
	var c caseReport
	var d turnEvidence
	ok, fail := 0, 1
	for _, tc := range []struct {
		id, rev string
		status  testStatus
		exit    *int
		want    bool
	}{
		{"first", "final", testPassed, &ok, true},
		{"other-version", "old", testFailed, &fail, true},
		{"recheck", "final", testFailed, &fail, false},
		{"retry", "final", testPassed, &ok, true},
		{"lost", "final", testUnknown, nil, false},
		{"final", "final", testPassed, &ok, true},
	} {
		runs.record("e", tc.id, tc.rev, tc.status)
		e.observe(&c, &d, core.Event{ExecutionID: "e", Tool: core.ToolCall{Name: "command", InvocationID: tc.id}, CommandExitCode: tc.exit})
		if e.verified["e"] != tc.want {
			t.Fatal(tc.id)
		}
	}
	if len(d.Tests) != 5 || d.Tests[1] != testFailed || d.Tests[3] != testUnknown || c.ToolFailures != 3 {
		t.Fatal("incomplete test evidence", d.Tests, c.ToolFailures)
	}
}
