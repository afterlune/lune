package commands

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/app/extensions/commands/worker"
	"github.com/afterlune/lune/app/internal/filelock"
	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/host/tool"
)

func TestWorkerSnapshotReadFailure(t *testing.T) {
	root := t.TempDir()
	w := immediateWorker{func(context.Context, tool.CommandRequest) (tool.CommandResult, error) { panic("no launch") }}
	m, store := managerForTest(t, w, tool.CommandOptions{WorkerRoot: root})
	ctx := identityContext()
	owner := tool.CallIdentityFromContext(ctx)
	id := strings.Repeat("c", 32)
	info := tool.CommandInfo{ID: id, SessionID: owner.SessionID, ExecutionID: owner.ExecutionID, AgentID: owner.AgentID, InvocationID: owner.InvocationID, Command: "fixture", Background: true, Status: tool.CommandRunning}
	r := Record{Supervised: true, Info: storage.CommandMetadata{CommandInfo: info}, Request: tool.CommandRequest{Command: info.Command, Background: true, InvocationID: info.InvocationID}}
	if err := store.SaveCommand(ctx, &r); err != nil {
		t.Fatal(err)
	}
	jobDir := filepath.Join(root, id)
	if err := os.Mkdir(jobDir, 0700); err != nil {
		t.Fatal(err)
	}
	lease, err := filelock.AcquireFileLock(filepath.Join(jobDir, "lease"))
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	if err := os.WriteFile(filepath.Join(jobDir, "state"), []byte("invalid snapshot"), 0600); err != nil {
		t.Fatal(err)
	}
	if list, err := m.List(ctx, owner.SessionID, ""); err != nil || len(list) != 1 || list[0].ID != id || !list[0].Status.Active() {
		t.Fatal("cannot inspect detached worker", list, err)
	}
	if page, err := m.Read(ctx, owner.SessionID, id, "", "", tool.CommandReadOptions{}); err != nil || page.Error == "" || !page.Command.Status.Active() {
		t.Fatal("no status warning", err, page.Command.Status)
	}
	if _, ok, err := m.Recover(ctx, owner, info.Command); !errors.Is(err, tool.ErrObservationPending) || ok {
		t.Fatal("unverified result", err)
	}
	if err := m.RestoreSession(ctx, owner.SessionID); err != nil {
		t.Fatal(err)
	}

	wait := func(condition func() bool) {
		t.Helper()
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			if condition() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("supervisor did not report expected state")
	}
	wait(func() bool {
		out, err := m.Read(ctx, owner.SessionID, id, "", "", tool.CommandReadOptions{})
		return err == nil && out.Command.Status.Active() && out.Error != ""
	})
	if err := m.RequireIdle(ctx, owner.SessionID); err == nil || !strings.Contains(err.Error(), id) {
		t.Fatal("deletion allowed while a worker owns its lease", err)
	}
	current, err := store.GetCommand(ctx, owner.SessionID, id)
	if err != nil || current.Info.Status != tool.CommandRunning {
		t.Fatal("wrote a false terminal record", err)
	}
	if _, err = os.Stat(filepath.Join(jobDir, "stop")); !os.IsNotExist(err) {
		t.Fatal("unasked stop", err)
	}
	snapshot := worker.Snapshot{ID: id, Invocation: owner.InvocationID, Status: tool.CommandRunning}
	publish := func() {
		data, err := json.Marshal(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		tmp := filepath.Join(jobDir, "tmp")
		if err := os.WriteFile(tmp, data, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, filepath.Join(jobDir, "state")); err != nil {
			t.Fatal(err)
		}
	}
	publish()
	wait(func() bool {
		out, err := m.Read(ctx, owner.SessionID, id, "", "", tool.CommandReadOptions{})
		return err == nil && out.Command.Status.Active() && out.Error == ""
	})
	snapshot.End = 6
	snapshot.Tail = []byte("before")
	publish()
	wait(func() bool {
		page, found, err := m.Recover(ctx, owner, info.Command)
		return err == nil && found && page.NextCursor == 6 && page.Output == "before"
	})
	if out, err := m.Read(ctx, owner.SessionID, id, "", "", tool.CommandReadOptions{Cursor: 6}); err != nil || out.NextCursor != 6 {
		t.Fatal("unreadable recovery cursor", out.NextCursor, err)
	}
	if err := os.WriteFile(filepath.Join(jobDir, "state"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	stopCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	stopped := make(chan error, 1)
	go func() { _, err := m.Stop(stopCtx, owner.SessionID, id, "", ""); stopped <- err }()
	wait(func() bool { _, err := os.Stat(filepath.Join(jobDir, "stop")); return err == nil })
	if err := m.RequireIdle(ctx, owner.SessionID); err == nil {
		t.Fatal("stop request alone released the session")
	}
	snapshot.Status = tool.CommandCancelled
	publish()
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	current, err = store.GetCommand(ctx, owner.SessionID, id)
	if err != nil || current.Info.Status != tool.CommandCancelled || m.HasJobs() {
		t.Fatal("did not store confirmed stop", err)
	}
	if err := m.RequireIdle(ctx, owner.SessionID); err != nil {
		t.Fatal(err)
	}
}

type lostLaunchAcknowledgement struct {
	immediateWorker
	ran bool
}

func (w lostLaunchAcknowledgement) LaunchWorker(ctx context.Context, req worker.Request) error {
	if w.ran {
		if err := w.immediateWorker.LaunchWorker(ctx, req); err != nil {
			return err
		}
	}
	return tool.ErrOutcomeUnknown
}

func TestLostLaunchAcknowledgement(t *testing.T) {
	for _, ran := range []bool{true, false} {
		var calls int
		w := lostLaunchAcknowledgement{immediateWorker: immediateWorker{func(context.Context, tool.CommandRequest) (tool.CommandResult, error) {
			calls++
			return tool.CommandResult{Output: "confirmed", ExitCode: new(0)}, nil
		}}, ran: ran}
		m, _ := managerForTest(t, w, tool.CommandOptions{WorkerRoot: t.TempDir()})
		out, err := m.Start(identityContext(), tool.CommandRequest{InvocationID: "invocation", Command: "fixture"}, 0, time.Second)
		if ran {
			if err != nil || out.Command.Status != tool.CommandSucceeded || out.Output != "confirmed" || calls != 1 {
				t.Fatal(out, err, calls)
			}
		} else if !errors.Is(err, tool.ErrOutcomeUnknown) || calls != 0 {
			t.Fatal("ambiguous dispatch treated as known", err, calls)
		}
	}
}
