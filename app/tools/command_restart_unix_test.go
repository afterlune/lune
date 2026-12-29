//go:build linux || darwin

package tools

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/app/adapters/storage/sqlite/session"
	"github.com/afterlune/lune/app/extensions/commands"
	"github.com/afterlune/lune/app/extensions/sandbox/executor"
	"github.com/afterlune/lune/app/internal/host/tool"
)

func TestCommandWorkerSurvivesHostExit(t *testing.T)        { commandRestart(t, false) }
func TestBackgroundWorkerSurvivesTwoHostExits(t *testing.T) { commandRestart(t, true) }
func commandRestart(t *testing.T, background bool) {
	command := "printf x >> starts; printf before; while [ ! -e resume ]; do sleep 0.05; done; "
	if !background {
		command += "printf '%1100000s' .; "
	}
	command += "printf after"
	dir := os.Getenv("LUNE_TEST_CRASH_DIR")
	child := dir != ""
	if !child {
		dir = t.TempDir()
		for _, phase := range []string{"start", "takeover"} {
			host := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$")
			host.Env = append(os.Environ(), "LUNE_TEST_CRASH_PHASE="+phase, "LUNE_TEST_CRASH_DIR="+dir, "LUNE_SANDBOX_TEST_HELPER="+sandboxHelperForTest(t))
			if b, err := host.CombinedOutput(); err != nil {
				t.Fatalf("child: %v %s", err, b)
			}
		}
	}
	workspace := filepath.Join(dir, "workspace")
	if err := os.MkdirAll(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := session.Open(filepath.Join(dir, "commands.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	identity := tool.CallIdentity{SessionID: "s", ExecutionID: "e", AgentID: "lead", InvocationID: "inv"}
	ctx := tool.WithCallIdentity(t.Context(), identity)
	m, err := commands.New(ctx, commands.NewDocumentStore(store), executor.SandboxedCommandExecutor{HelperPath: sandboxHelperForTest(t)}, tool.CommandOptions{WorkerRoot: filepath.Join(dir, "workers")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("LUNE_TEST_CRASH_PHASE") == "start" {
		if err = m.OpenScope("e", ctx); err != nil {
			t.Fatal(err)
		}
		_, err = m.Start(ctx, tool.CommandRequest{Workspace: workspace, Command: command, Background: background, InvocationID: "inv", Sandbox: tool.SandboxPolicy{PermissionMode: "workspace", Workspace: workspace}}, 15*time.Second, 0)
		if err != nil {
			t.Fatal(err)
		}
		if background {
			if err = m.StopScope(ctx, "e", ""); err != nil {
				t.Fatal(err)
			}
		}
		// For a completed task, Neither a queue nor an open execution scope
		// remains to trigger recovery of its background worker.
		os.Exit(0)
	}
	if background {
		err = m.RestoreSession(ctx, "s")
	} else {
		err = m.OpenScope("e", ctx)
	}
	if err != nil || !m.HasJobs() {
		t.Fatal("detached worker not claimed", err)
	}
	if child {
		os.Exit(0)
	}
	defer m.Close(context.Background())
	limit := time.Now().Add(8 * time.Second)
	var id string
	for {
		page, found, err := m.Recover(ctx, identity, command)
		if err != nil || !found || !page.Command.Status.Active() {
			t.Fatalf("recover: %v %v %+v", found, err, page)
		}
		if page.Output == "before" {
			id = page.Command.ID
			break
		}
		if time.Now().After(limit) {
			t.Fatal("no worker progress")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err = m.RequireIdle(ctx, "s"); err == nil || !strings.Contains(err.Error(), id) {
		t.Fatal("active command did not prevent deletion", err)
	}
	if err = os.WriteFile(filepath.Join(workspace, "resume"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for {
		page, err := m.Read(ctx, "s", id, "e", "lead", tool.CommandReadOptions{Cursor: 6, Wait: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		if !page.Command.Status.Active() {
			if page.Command.Status != tool.CommandSucceeded || background && page.Output != "after" {
				t.Fatalf("lost command status or output: %s (%d bytes)", page.Command.Status, len(page.Output))
			}
			break
		}
		if time.Now().After(limit) {
			t.Fatal("worker did not finish")
		}
	}
	if !background {
		first, err := m.Read(ctx, "s", id, "e", "lead", tool.CommandReadOptions{})
		if err != nil || first.Gap == nil || first.Gap.From != first.NextCursor || first.Gap.To-first.Gap.From != first.EndCursor-commands.OutputLimit {
			t.Fatalf("retention gap after host exit: %v, %v", first.Gap, err)
		}
		normal := first.Observation(ctx, tool.OutputLimit{}, false)
		args, _ := json.Marshal(commandArguments{Command: command})
		recovered, found, err := (CommandTool{Manager: m}).LookupInvocation(ctx, args)
		if err != nil || !found || recovered.Output != normal.Output || len(recovered.Output) > 8192 ||
			!strings.Contains(normal.Output, "before") || !strings.Contains(normal.Output, "after") {
			t.Fatalf("recovered preview: found=%v bytes=%d err=%v", found, len(recovered.Output), err)
		}
	}
	if data, err := os.ReadFile(filepath.Join(workspace, "starts")); err != nil || string(data) != "x" {
		t.Fatalf("duplicate process or missing start: %q %v", data, err)
	}
}
