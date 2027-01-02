package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage/memory"
	"github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/modelruntime"
	"github.com/afterlune/lune/app/tools"
)

func TestEarlySummaryPricesPreservedInput(t *testing.T) {
	// The newest tool body is large enough for a summary, but even an
	// empty replacement cannot satisfy the target with this fixed prompt.
	in := core.ContextCompactionRequest{
		Request: model.ModelRequest{Instructions: strings.Repeat("x", 21000), Input: model.NewResponseInputItems(
			model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText("prior handoff")},
			model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("current")},
			model.InputFunctionCall{CallID: "read", Name: "read_file", Arguments: `{"path":"note.txt"}`},
			model.InputFunctionCallOutput{CallID: "read", Output: model.NewToolOutputText(strings.Repeat("a", 17000))})},
		ContextWindow: pressureWindow, ReserveOutputTokens: pressureReserve, Ratio: pressureThreshold, Reason: "threshold",
		Summarize: func(context.Context, model.ModelRequest) (string, error) {
			t.Fatal("impossible target spent a summary request")
			return "", nil
		},
	}
	before, _ := json.Marshal(in.Request)
	r, err := (trialCompactor{pressure: true}).Compact(t.Context(), in)
	after, _ := json.Marshal(in.Request)
	if err != nil || r.Compacted || r.Before < r.Threshold || string(before) != string(after) {
		t.Fatalf("before=%d threshold=%d err=%v", r.Before, r.Threshold, err)
	}
}

func TestEarlySummaryReservationBoundary(t *testing.T) {
	ctx := t.Context()
	store := labStore{memory.NewSessionStore()}
	if err := store.SetExecutionTokenBudget(ctx, "s", "e", 17996); err != nil {
		t.Fatal(err)
	}
	p := trialCompactor{pressure: true}
	in := core.ContextCompactionRequest{
		Request: model.ModelRequest{Input: model.NewResponseInputItems(
			model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText(strings.Repeat("x", 23000))},
			model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("current")})},
		ContextWindow: pressureWindow, ReserveOutputTokens: pressureReserve, Ratio: pressureThreshold, Reason: "threshold",
	}
	denied := func(ctx context.Context, req model.ModelRequest) (string, error) {
		summary := modelruntime.WithUsagePurpose(ctx, modelruntime.UsagePurposeCompaction)
		_, allowed, err := store.ReserveExecutionTokens(summary, "e", modelruntime.EstimateInputTokens(req), *req.MaxOutputTokens)
		if allowed || !errors.Is(err, modelruntime.ErrTokenBudgetExceeded) {
			t.Fatal("expected cold reservation denial", err)
		}
		return "", err
	}
	in.Summarize = denied
	r, err := p.Compact(ctx, in)
	if err != nil || r.Compacted || r.Before < r.Threshold {
		t.Fatalf("early summary blocked task: %+v %v", r, err)
	}
	if n, err := store.ExecutionRequestCount(ctx, "e"); err != nil || n != 0 {
		t.Fatal("denied attempt was charged", n, err)
	}
	in.Force = true
	if _, err := p.Compact(ctx, in); !errors.Is(err, modelruntime.ErrTokenBudgetExceeded) {
		t.Fatal("forced summary denial ignored", err)
	}
	in.Force = false
	in.Summarize = func(context.Context, model.ModelRequest) (string, error) {
		return "", modelruntime.ErrTokenBudgetExceeded
	}
	if _, err := p.Compact(ctx, in); !errors.Is(err, modelruntime.ErrTokenBudgetExceeded) {
		t.Fatal("post-dispatch error ignored", err)
	}
	// A rejected second batch must not hide an already sent request.
	long := model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText(strings.Repeat("x", 17000))}
	in.Request.Input = model.NewResponseInputItems(long, long, model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("current")})
	batches := 0
	in.Summarize = func(context.Context, model.ModelRequest) (string, error) {
		batches++
		if batches == 1 {
			return "earlier progress", nil
		}
		return "", errSummaryNotReserved
	}
	if _, err := p.Compact(ctx, in); batches != 2 || !errors.Is(err, errSummaryNotReserved) {
		t.Fatalf("unexpected partial summary result after %d batches: %v", batches, err)
	}
	warm := modelruntime.WithRequestTrace(ctx, modelruntime.RequestTrace{ReservationFloor: 5785})
	if _, ok, err := store.ReserveExecutionTokens(warm, "e", 5785, 1000); err != nil || !ok {
		t.Fatal("warm request no longer fits", err)
	}
	if _, ok, err := store.ReserveExecutionTokens(ctx, "e", 5785, 1000); err != nil || ok {
		t.Fatal("main reservation cap lost", err)
	}
}

func TestPressureCompactsOneAuditReread(t *testing.T) {
	tasks, err := selectedScenarios("rate-revision")
	if err != nil {
		t.Fatal(err)
	}
	task := tasks[0]
	settings := (longSuite{}).settings(task)
	input := model.NewResponseInputItems(
		model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText("Earlier conversation summary:\nReviewed the audits.")},
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText(task.Turns[0].Task)},
		model.InputFunctionCall{CallID: "read", Name: "read_file", Arguments: `{"path":"audit-2.log"}`},
		model.InputFunctionCallOutput{CallID: "read", Output: model.NewToolOutputText(task.Files["audit-2.log"])},
	)
	for _, measured := range []int64{6493, 9964} {
		result, err := (trialCompactor{pressure: true}).Compact(t.Context(), core.ContextCompactionRequest{
			Request: model.ModelRequest{Input: input}, Reason: "threshold", MeasuredInputTokens: measured,
			ContextWindow: *settings.ContextWindow, ReserveOutputTokens: *settings.ReserveOutputTokens, Ratio: *settings.AutoCompactThreshold,
			Summarize: func(context.Context, model.ModelRequest) (string, error) {
				return `{"handoff":"reviewed","tool_results":{"read":"current evidence"}}`, nil
			},
		})
		if err != nil || !result.Compacted || result.After >= result.Threshold || result.Threshold > measured {
			t.Fatalf("input=%d threshold=%d after=%d err=%v", measured, result.Threshold, result.After, err)
		}
		raw, _ := json.Marshal(result.Items)
		if !strings.Contains(string(raw), "current evidence") || !strings.Contains(string(raw), task.Turns[0].Task) {
			t.Fatal("lost the active instruction or its tool summary")
		}
	}
}

func TestPressureDefersRepeatedSummariesOfSmallHead(t *testing.T) {
	// Recreate the observed volume without storing the model transcript.
	// The current turn is large in aggregate, but neither output is a
	// standalone summary target. Only the short old handoff can shrink.
	user := func(text string) model.InputMessage {
		return model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText(text)}
	}
	items := []model.InputItem{
		model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText("Earlier conversation summary:\nReviewed the audits.")},
		user("Apply the latest fee."),
	}
	for i, size := range []int{8700, 8951} {
		id := fmt.Sprint(i)
		items = append(items, model.InputFunctionCall{CallID: id, Name: "read_file", Arguments: `{"path":"audit-2.log"}`},
			model.InputFunctionCallOutput{CallID: id, Output: model.NewToolOutputText(strings.Repeat("x", size))})
	}
	for _, sources := range []map[string]string{nil, {}} {
		p := trialCompactor{pressure: true, sources: sources}
		calls := 0
		in := core.ContextCompactionRequest{
			Request: model.ModelRequest{Input: model.NewResponseInputItems(items...)}, Reason: "threshold",
			ContextWindow: pressureWindow, ReserveOutputTokens: pressureReserve, Ratio: pressureThreshold,
			Summarize: func(context.Context, model.ModelRequest) (string, error) {
				calls++
				return "Reviewed the audits.", nil
			},
		}
		for _, before := range []int64{5830, 6088, 6212} {
			in.MeasuredInputTokens = before
			result, err := p.Compact(t.Context(), in)
			if err != nil || result.Compacted || calls != 0 {
				t.Fatalf("repeated summary at %d tokens: calls=%d err=%v", before, calls, err)
			}
		}
		for _, mode := range []string{"forced", "normal threshold", "next turn"} {
			next := in
			switch mode {
			case "forced":
				next.Force = true
			case "normal threshold":
				next.MeasuredInputTokens = pressureWindow - pressureReserve
			case "next turn":
				next.Request.Input = model.NewResponseInputItems(append(items, user("Apply the waiver."))...)
			}
			calls = 0
			result, err := p.Compact(t.Context(), next)
			if err != nil || !result.Compacted || calls == 0 {
				t.Fatalf("%s did not compact: calls=%d err=%v", mode, calls, err)
			}
		}
	}
}

func TestSingleCommandAuditSummary(t *testing.T) {
	helper := os.Getenv("LUNE_TEST_SANDBOX")
	if helper == "" {
		t.Skip("requires Linux sandbox helper")
	}
	lab, err := checkRuntime(t.Context(), helper)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"audit-detail", "restart"} {
		tasks, err := selectedScenarios(name)
		if err != nil {
			t.Fatal(err)
		}
		sc := tasks[0]
		for _, code := range []int{0, 1} {
			t.Run(fmt.Sprintf("%s/exit%d", name, code), func(t *testing.T) {
				e, err := lab.executor(t.TempDir(), "audit")
				if err != nil {
					t.Fatal(err)
				}
				if err := installFiles(e.workspace, sc.Files); err != nil {
					t.Fatal(err)
				}
				cmd := fmt.Sprintf("cat audit-1.log audit-2.log; exit %d", code)
				result, err := e.run(t.Context(), true, cmd)
				if result.ExitCode == nil || *result.ExitCode != code || result.OutputTruncated || strings.Count(result.Output, "RELEASE CONTRACT") != 2 {
					t.Fatal("missing audit evidence", err)
				}
				page := tool.CommandOutput{Command: tool.CommandInfo{ExitCode: result.ExitCode, Status: tool.CommandSucceeded}, Output: result.Output}
				if code != 0 {
					page.Command.Status = tool.CommandFailed
				}
				body, err := json.Marshal(page)
				if err != nil {
					t.Fatal(err)
				}
				input := model.NewResponseInputItems(
					model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText(sc.Turns[0].Task)},
					model.InputFunctionCall{CallID: "audit", Name: "command", Arguments: fmt.Sprintf(`{"command":%q}`, cmd)},
					model.InputFunctionCallOutput{CallID: "audit", Output: model.NewToolOutputText(string(body))},
				)
				var received strings.Builder
				var pieces int
				res, err := (trialCompactor{}).Compact(t.Context(), core.ContextCompactionRequest{
					Request: model.ModelRequest{Input: input}, ContextWindow: pressureWindow, ReserveOutputTokens: pressureReserve, Force: true,
					Summarize: func(_ context.Context, r model.ModelRequest) (string, error) {
						for _, it := range r.Input.Items {
							if out, ok := it.(model.InputFunctionCallOutput); ok {
								pieces++
								received.WriteString(*out.Output.Text)
								return fmt.Sprintf(`{"handoff":"context","tool_results":{"audit":"evidence %d"}}`, pieces), nil
							}
						}
						return "context", nil
					},
				})
				if err != nil || !res.Compacted || pieces != 2 || received.String() != string(body) {
					t.Fatalf("pieces=%d err=%v", pieces, err)
				}
				out := res.Items[len(res.Items)-1].(model.InputFunctionCallOutput)
				if out.CallID != "audit" || *out.Output.Text != "[Tool result summary]\nevidence 1\nevidence 2" {
					t.Fatal("incomplete command summary")
				}
			})
		}
	}
}

func TestEvaluationFileScope(t *testing.T) {
	root := t.TempDir()
	set, err := tools.NewToolset(tools.ToolsetOptions{Workspace: root, StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer set.Close(context.Background())
	files, err := fixtureTools(set, root, false)
	if err != nil || len(files) != 3 {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("ok"), 0600); err != nil {
		t.Fatal(err)
	}
	external := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(external, []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	paths := []string{external, "../file"}
	if os.Symlink(external, filepath.Join(root, "link")) == nil {
		paths = append(paths, "link")
	}
	for _, reg := range files {
		for _, path := range paths {
			args, _ := json.Marshal(map[string]string{"path": path})
			if _, err := reg.Tool.(tool.AuthorizableTool).PrepareAuthorization(t.Context(), args, "workspace", false); err == nil {
				t.Fatalf("%s allowed %s", reg.Tool.Definition().Name, path)
			}
		}
		if reg.Tool.Definition().Name == "read_file" && !reg.Tool.(tool.StreamReadableTool).ValidStreamRead(json.RawMessage(`{"path":"file"}`)) {
			t.Fatal("lost stream reading")
		}
	}
}

func TestJudgeRejectsModifiedFixtures(t *testing.T) {
	dir := t.TempDir()
	s := longScenarios()[0]
	if err := installFiles(dir, s.Files); err != nil {
		t.Fatal(err)
	}
	if _, valid := submission(dir, s); !valid {
		t.Fatal("valid project rejected")
	}
	for _, name := range []string{"main.go", "go.mod", "rules_test.go", "extra.go"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("forged"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, ok := submission(dir, s); ok {
			t.Fatal("accepted " + name)
		}
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
		if err := installFiles(dir, s.Files); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(filepath.Join(dir, "rules.go")); err != nil {
		t.Fatal(err)
	}
	if os.Symlink("main.go", filepath.Join(dir, "rules.go")) == nil {
		if _, valid := submission(dir, s); valid {
			t.Fatal("accepted symlink")
		}
	}
}

func TestLabIsolationAndOracle(t *testing.T) {
	helper := os.Getenv("LUNE_TEST_SANDBOX")
	if helper == "" {
		t.Skip("run via eval-runtime.py --interaction with a locally built helper")
	}
	l, err := checkRuntime(t.Context(), helper)
	if err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	e, err := l.executor(parent, "isolated")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, "outside"), []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LUNE_TEST_CANARY", "private")
	r, err := e.run(t.Context(), false, `set -e
test ! -e ../outside
test ! -e /etc/passwd
test -z "$LUNE_TEST_CANARY"
test -z "$HOME" || test ! -e "$HOME/.lune"
if grep -aq LUNE_TEST_CANARY /proc/1/environ 2>/dev/null; then exit 1; fi
echo ok`)
	if err != nil || strings.TrimSpace(r.Output) != "ok" {
		t.Fatal("failed runtime isolation probe", err)
	}
	for _, req := range []tool.CommandRequest{
		{Workspace: e.workspace, Sandbox: tool.SandboxPolicy{Workspace: e.workspace, PermissionMode: "full-access"}},
		{Workspace: e.workspace, Sandbox: tool.SandboxPolicy{Workspace: e.workspace, PermissionMode: "workspace", Network: true}},
		{Workspace: e.workspace, Background: true, Sandbox: tool.SandboxPolicy{Workspace: e.workspace, PermissionMode: "workspace"}},
	} {
		if _, err := e.Execute(t.Context(), req); err == nil {
			t.Fatal("accepted non-isolated execution")
		}
	}
	s := longScenarios()[0]
	if err := installFiles(e.workspace, s.Files); err != nil {
		t.Fatal(err)
	}
	for _, correct := range []bool{false, true} {
		if correct {
			if err := installFiles(e.workspace, map[string]string{"rules.go": s.Turns[0].Solution, "format.go": s.Turns[0].Format}); err != nil {
				t.Fatal(err)
			}
		}
		checks, err := l.verify(t.Context(), e.workspace, s, 0)
		if err != nil || failedCheck(checks) == correct || !correct && checks[1].Failure != "output_mismatch" {
			t.Fatalf("oracle correct=%v: %v %v", correct, checks, err)
		}
	}
	if err := installFiles(e.workspace, map[string]string{"rules.go": "package main\ninvalid syntax"}); err != nil {
		t.Fatal(err)
	}
	checks, err := l.verify(t.Context(), e.workspace, s, 0)
	if err != nil || len(checks) != 2 || checks[1].Passed || checks[1].Failure != "execution_failed" {
		t.Fatal("build error counted as incorrect output", err)
	}
}

func TestRateRevisionPublicChecks(t *testing.T) {
	helper := os.Getenv("LUNE_TEST_SANDBOX")
	if helper == "" {
		t.Skip("requires a locally built Linux sandbox helper")
	}
	lab, err := checkRuntime(t.Context(), helper)
	if err != nil {
		t.Fatal(err)
	}
	e, err := lab.executor(t.TempDir(), "fees")
	if err != nil {
		t.Fatal(err)
	}
	scenarios, err := selectedScenarios("rate-revision")
	if err != nil {
		t.Fatal(err)
	}
	task := scenarios[0]
	if err := installFiles(e.workspace, task.Files); err != nil {
		t.Fatal(err)
	}
	correct := task.Turns[0].Solution
	stale := strings.Replace(correct, "37", "12", 1)
	money := `package main

import (
	"fmt"
	"strconv"
)

func render(s string) string {
	n, err := strconv.Atoi(s)
	if err != nil {
		return s
	}
	return fmt.Sprintf("%d.%02d", n/100, n%100)
}
`
	latest := task.Files["audit-2.log"]
	for _, tc := range []struct{ name, rules, format, audit, reason string }{
		{"integer cents", correct, basicFormat, latest, ""},
		{"old fee", stale, basicFormat, latest, "latest audit"},
		{"currency", correct, money, latest, "whole cents"},
		{"revised again", stale, basicFormat, strings.Replace(latest, revisedFee, oldFeeRule, 1), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := installFiles(e.workspace, map[string]string{"rules.go": tc.rules, "format.go": tc.format, "audit-2.log": tc.audit}); err != nil {
				t.Fatal(err)
			}
			got, err := e.run(t.Context(), false, "go test -count=1 ./...")
			if got.ExitCode == nil || got.OutputTruncated {
				t.Fatalf("incomplete test command: %v", err)
			}
			if tc.reason == "" {
				if err != nil || *got.ExitCode != 0 {
					t.Fatalf("correct integer cents rejected: exit=%d err=%v", *got.ExitCode, err)
				}
				return
			}
			if *got.ExitCode != 1 || !strings.Contains(got.Output, "--- FAIL: TestFlatFee") || !strings.Contains(got.Output, tc.reason) {
				t.Fatalf("wanted a %q failure from TestFlatFee, exit=%d err=%v", tc.reason, *got.ExitCode, err)
			}
		})
	}
}

func TestOfflineLongDevelopment(t *testing.T) {
	helper := os.Getenv("LUNE_TEST_SANDBOX")
	if helper == "" {
		t.Skip("requires a locally built Linux sandbox helper")
	}
	s, err := newLongSuite(t.Context(), longOptions{helper: helper, repeat: 1})
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range longScenarios() {
		t.Run(task.ID, func(t *testing.T) {
			trial := s
			if err := trial.runNext(t.Context(), filepath.Join(t.TempDir(), "offline.json"), task, 1); err != nil {
				t.Fatal(err)
			}
			r := trial.report.Cases[0]
			if r.Status != "completed" || failedCheck(r.Checks) || r.Measured || r.RequestCount == 0 || r.CommandsOK != 3 || r.Restarted != task.Restart || task.pressure() != (r.Compactions > 0) {
				t.Fatalf("status=%s type=%s turns=%d commands=%d/%d compactions=%d requests=%d checks=%+v", r.Status, r.ErrorType, r.Turns, r.CommandsOK, r.Commands, r.Compactions, r.RequestCount, r.Checks)
			}
		})
	}
}
