package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/tools"
)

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
