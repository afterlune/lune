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
	"github.com/afterlune/lune/app/extensions/commands/worker"
	"github.com/afterlune/lune/app/extensions/sandbox/executor"
	"github.com/afterlune/lune/app/extensions/sandbox/sandbox"
	"github.com/afterlune/lune/app/internal/host/tool"
)

func TestInteractiveTerminalRecovery(t *testing.T) {
	if !sandbox.Diagnostics().BwrapAvailable {
		t.Skip("requires bubblewrap")
	}
	dir := os.Getenv("LUNE_TEST_TERMINAL_DIR")
	child := dir != ""
	if !child {
		dir = t.TempDir()
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestInteractiveTerminalRecovery$")
		cmd.Env = append(os.Environ(), "LUNE_TEST_TERMINAL_DIR="+dir, "LUNE_SANDBOX_TEST_HELPER="+sandboxHelperForTest(t))
		if data, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, data)
		}
	}
	ws := filepath.Join(dir, "workspace")
	if err := os.MkdirAll(ws, 0700); err != nil {
		t.Fatal(err)
	}
	db, err := session.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	owner := tool.CallIdentity{SessionID: "s", ExecutionID: "e", AgentID: "lead", InvocationID: "launch"}
	ctx := tool.WithCallIdentity(t.Context(), owner)
	executor := executor.SandboxedCommandExecutor{HelperPath: sandboxHelperForTest(t)}
	m, err := commands.New(ctx, commands.NewDocumentStore(db, ""), executor, tool.CommandOptions{WorkerRoot: filepath.Join(dir, "workers")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.OpenScope("e", ctx); err != nil {
		t.Fatal(err)
	}
	defer m.Close(context.Background())
	const command = `test -t 0 && test -t 1 || exit 4; touch leak 2>/dev/null && exit 5; printf '\033[?1049h\033[2J\033[H中文>'; read a; read b; printf '\033[?1049l'; stty size; printf 'got=%s,%s' "$a" "$b"`
	if child {
		c := CommandTool{Executor: executor, Workspace: ws, Manager: m}
		raw, _ := json.Marshal(map[string]any{"command": command, "tty": true, "timeout_ms": 20000, "yield_time_ms": 400})
		prep, e := c.PrepareAuthorization(ctx, raw, "workspace", false)
		if e != nil || !prep.RequireApproval {
			t.Fatal(prep, e)
		}
		if _, e = c.PrepareAuthorization(ctx, raw, "read-only", true); e == nil {
			t.Fatal("accepted read-only")
		}
		if c.Run(ctx, raw).Err == nil {
			t.Fatal("unapproved launch")
		}
		approved, e := c.FinalizeAuthorization(ctx, raw, prep)
		if e != nil {
			t.Fatal(e)
		}
		r := c.Run(approved, raw)
		if r.Err != nil {
			t.Fatal(r.Err)
		}
		started := *r.Details.Command
		for range 5 {
			if strings.Contains(started.Output, "中文>") {
				os.Exit(0)
			}
			var rev uint64
			if started.Screen != nil {
				rev = started.Screen.Revision
			}
			started, err = m.Read(ctx, "s", started.Command.ID, "e", "lead", tool.CommandReadOptions{Wait: time.Second, AfterRevision: rev})
			if err != nil {
				t.Fatal(err)
			}
		}
		t.Fatalf("start %+v", started)
	}
	out, ok, err := m.Recover(ctx, owner, command)
	if err != nil || !ok || out.Screen == nil || !out.Screen.Alternate || !strings.Contains(out.Output, "中文>") {
		t.Fatalf("recovery %+v %v", out, err)
	}
	id := out.Command.ID
	send := func(inv, text string, resize *tool.TerminalSize, rev uint64) (tool.CommandOutput, error) {
		owner.InvocationID = inv
		return m.Input(tool.WithCallIdentity(ctx, owner), id, worker.Input{Revision: rev, Text: text, Resize: resize})
	}
	first := out.Screen.Revision
	owner.AgentID = "sibling"
	if _, e := send("foreign", "x", nil, first); e == nil {
		t.Fatal("input from sibling")
	}
	owner.AgentID = "lead"
	out, err = send("resize", "", &tool.TerminalSize{Rows: 30, Cols: 90}, first)
	if err != nil || out.Screen.Rows != 30 {
		t.Fatal(out, err)
	}
	if _, e := send("stale", "x", nil, first); e == nil {
		t.Fatal("stale input")
	}
	rev := out.Screen.Revision
	out, err = send("first", "one\r", nil, rev)
	if err != nil {
		t.Fatal(err)
	}
	if _, e := send("first", "one\r", nil, rev); e != nil {
		t.Fatal(e)
	}
	out, err = send("last", "two\r", nil, out.Screen.Revision)
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if !out.Command.Status.Active() {
			break
		}
		out, err = m.Read(ctx, "s", id, "e", "lead", tool.CommandReadOptions{Wait: time.Second, AfterRevision: out.Screen.Revision})
		if err != nil {
			t.Fatal(err)
		}
	}
	if out.Command.Status != tool.CommandSucceeded || !strings.Contains(out.Output, "got=one,two") || !strings.Contains(out.Output, "30 90") {
		t.Fatalf("final %+v", out)
	}
	if _, err = os.Stat(filepath.Join(ws, "leak")); !os.IsNotExist(err) {
		t.Fatal("write escaped")
	}

	// Even a program which never writes a prompt needs a usable revision.
	owner.InvocationID = "silent"
	silent := tool.WithCallIdentity(ctx, owner)
	c := CommandTool{Executor: executor, Workspace: ws, Manager: m}
	raw := json.RawMessage(`{"command":"read a","tty":true,"timeout_ms":10000}`)
	prep, err := c.PrepareAuthorization(silent, raw, "workspace", false)
	if err != nil {
		t.Fatal(err)
	}
	approved, err := c.FinalizeAuthorization(silent, raw, prep)
	if err != nil {
		t.Fatal(err)
	}
	r := c.Run(approved, raw)
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	id = r.Details.Command.Command.ID
	out, err = m.Read(ctx, "s", id, "e", "lead", tool.CommandReadOptions{Wait: time.Second})
	if err != nil || out.Screen == nil || out.Screen.Revision == 0 || out.Output != "" {
		t.Fatalf("silent terminal %+v %v", out, err)
	}
	rev = out.Screen.Revision
	if out, err = m.Stop(ctx, "s", id, "e", "lead"); err != nil || out.Command.Status != tool.CommandCancelled {
		t.Fatal(out, err)
	}
	if _, err = send("late", "x", nil, rev); err == nil {
		t.Fatal("input after stop")
	}

	// A terminal belongs to the execution, but input requires an open attempt.
	owner.InvocationID = "control"
	control := tool.WithCallIdentity(ctx, owner)
	raw = json.RawMessage(`{"command":"read a || printf 'EOF received'","tty":true,"timeout_ms":12000}`)
	prep, err = c.PrepareAuthorization(control, raw, "workspace", false)
	if err != nil {
		t.Fatal(err)
	}
	approved, err = c.FinalizeAuthorization(control, raw, prep)
	if err != nil {
		t.Fatal(err)
	}
	r = c.Run(approved, raw)
	if r.Err != nil || r.Details == nil || r.Details.Command.Screen == nil {
		t.Fatal("control terminal", r.Err)
	}
	id = r.Details.Command.Command.ID
	rev = r.Details.Command.Screen.Revision
	if err = m.EndAttempt(ctx, "e"); err != nil {
		t.Fatal(err)
	}
	if _, err = send("during-pause", "x", nil, rev); err == nil {
		t.Fatal("accepted input between attempts")
	}
	if err = m.OpenScope("e", ctx); err != nil {
		t.Fatal(err)
	}
	input := CommandInputTool{Manager: m}
	raw, _ = json.Marshal(map[string]any{"command_id": id, "revision": rev, "key": "ctrl-d"})
	owner.InvocationID = "key"
	keyCtx := tool.WithCallIdentity(ctx, owner)
	if _, err := input.PrepareAuthorization(keyCtx, raw, "read-only", true); err == nil {
		t.Fatal("input after permission reduction")
	}
	prep, err = input.PrepareAuthorization(keyCtx, raw, "workspace", false)
	if err != nil {
		t.Fatal(err)
	}
	approved, err = input.FinalizeAuthorization(keyCtx, raw, prep)
	if err != nil {
		t.Fatal(err)
	}
	if r = input.Run(approved, raw); r.Err != nil {
		t.Fatal("ctrl-d", r.Err)
	}
	out = *r.Details.Command
	for range 5 {
		if !out.Command.Status.Active() {
			break
		}
		out, err = m.Read(ctx, "s", id, "e", "lead", tool.CommandReadOptions{Wait: time.Second, AfterRevision: out.Screen.Revision})
		if err != nil {
			t.Fatal(err)
		}
	}
	if !strings.Contains(out.Output, "EOF received") || out.Command.Status != tool.CommandSucceeded {
		t.Fatalf("control action failed: %+v", out)
	}
	if err = m.FinishExecution(ctx, "s", "e"); err != nil {
		t.Fatal(err)
	}

}
