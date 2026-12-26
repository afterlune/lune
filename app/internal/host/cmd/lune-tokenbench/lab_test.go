package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/tools"
)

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
		if err != nil || failedCheck(checks) == correct {
			t.Fatalf("oracle correct=%v: %v %v", correct, checks, err)
		}
	}
}

func TestOfflineLongDevelopment(t *testing.T) {
	helper := os.Getenv("LUNE_TEST_SANDBOX")
	if helper == "" {
		t.Skip("requires a locally built Linux sandbox helper")
	}
	s, err := newLongSuite(t.Context(), false, "", "", helper, 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range longScenarios() {
		t.Run(task.ID, func(t *testing.T) {
			r, err := s.run(t.Context(), task, 1)
			if err != nil || r.Status != "completed" || failedCheck(r.Checks) || r.Measured || r.RequestCount == 0 || r.CommandsOK != 3 || r.Restarted != task.Restart || task.pressure() != (r.Compactions > 0) {
				t.Fatalf("status=%s err=%v type=%s turns=%d commands=%d/%d compactions=%d requests=%d checks=%+v", r.Status, err, r.ErrorType, r.Turns, r.CommandsOK, r.Commands, r.Compactions, r.RequestCount, r.Checks)
			}
		})
	}
}
