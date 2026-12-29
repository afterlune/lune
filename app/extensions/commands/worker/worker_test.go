package worker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"testing"
	"time"

	"github.com/afterlune/lune/app/internal/host/tool"
)

type runner func(context.Context, tool.CommandRequest) (tool.CommandResult, error)

func (f runner) Execute(ctx context.Context, c tool.CommandRequest) (tool.CommandResult, error) {
	return f(ctx, c)
}

func TestCommandClaimAndCancellation(t *testing.T) {
	id := make([]byte, 16)
	rand.Read(id)
	h, err := Open(t.TempDir(), hex.EncodeToString(id), "inv")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(h.dir, 0700); err != nil {
		t.Fatal(err)
	}
	req := Request{Directory: h.dir, ID: h.id, Command: tool.CommandRequest{InvocationID: h.inv}, Deadline: time.Now().Add(5 * time.Second)}
	started := make(chan struct{})
	run := runner(func(ctx context.Context, req tool.CommandRequest) (tool.CommandResult, error) {
		_ = req.OnOutput(make([]byte, OutputLimit+7))
		close(started)
		<-ctx.Done()
		return tool.CommandResult{}, ctx.Err()
	})
	done := make(chan error, 1)
	go func() { done <- Serve(req, io.Discard, run) }()
	select {
	case <-started:
	case err := <-done:
		t.Fatal(err)
	}
	if Serve(req, io.Discard, run) == nil {
		t.Fatal("duplicate live claim")
	}
	if err = h.Stop(); err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	got, err := h.Read()
	if err != nil || got.Status != tool.CommandCancelled || len(got.Head) == 0 || len(got.Head)+len(got.Tail) != OutputLimit || got.End != OutputLimit+7 {
		t.Fatalf("snapshot: %v %d %s", err, got.End, got.Status)
	}
	if Serve(req, io.Discard, run) == nil {
		t.Fatal("duplicate terminal claim")
	}
	h.inv = "wrong"
	if _, err = h.Read(); !errors.Is(err, ErrLost) {
		t.Fatal("accepted wrong identity")
	}
}

func TestLostWorkerRequiresReconciliation(t *testing.T) {
	h, _ := Open(t.TempDir(), "0123456789abcdef0123456789abcdef", "inv")
	if err := os.Mkdir(h.dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := h.save(Snapshot{ID: h.id, Invocation: h.inv, Status: tool.CommandRunning}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Read(); !errors.Is(err, ErrLost) {
		t.Fatal("stale running state mistaken for a live owner")
	}
}

func TestTakeoverDuringWorkerHandshake(t *testing.T) {
	h, _ := Open(t.TempDir(), "0123456789abcdef0123456789abcdef", "inv")
	if err := os.Mkdir(h.dir, 0700); err != nil {
		t.Fatal(err)
	}
	lock, err := h.lock()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if _, err := h.Takeover(0); !errors.Is(err, ErrStarting) {
		t.Fatal("unpublished claim was assumed lost", err)
	}
	if err := h.save(Snapshot{ID: h.id, Invocation: h.inv, Status: tool.CommandRunning}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Takeover(1); !errors.Is(err, ErrUnverified) {
		t.Fatal("accepted a regressing cursor", err)
	}
	if _, err := h.Takeover(0); err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Takeover(0); !errors.Is(err, ErrLost) {
		t.Fatal("lost lease accepted", err)
	}
}

func TestUnverifiedSnapshotRequiresLeaseLoss(t *testing.T) {
	h, err := Open(t.TempDir(), "0123456789abcdef0123456789abcdef", "inv")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(h.dir, 0700); err != nil {
		t.Fatal(err)
	}
	lock, err := h.lock()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	for _, s := range []Snapshot{
		{ID: h.id, Invocation: "foreign", Status: tool.CommandSucceeded},
		{ID: h.id, Invocation: h.inv, Status: "invalid"},
		{ID: h.id, Invocation: h.inv, Status: tool.CommandRunning, End: 0, Tail: []byte("bad")},
		{ID: h.id, Invocation: h.inv, Status: tool.CommandRunning, End: 32, Tail: []byte("short")},
		{ID: h.id, Invocation: h.inv, Status: tool.CommandRunning, End: OutputLimit + 1, Head: []byte("forged"), Tail: []byte("tail")},
		{ID: h.id, Invocation: h.inv, Status: tool.CommandRunning, End: 8, Screen: &tool.TerminalScreen{Revision: 9}},
	} {
		if err = h.save(s); err != nil {
			t.Fatal(err)
		}
		if _, err = h.Takeover(0); !errors.Is(err, ErrUnverified) {
			t.Fatal("assumed a live worker was lost", err)
		}
	}
	if err = lock.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = h.Takeover(0); !errors.Is(err, ErrLost) {
		t.Fatal("lease loss not reconciled", err)
	}
}

func TestWorkerMissingExit(t *testing.T) {
	h, err := Open(t.TempDir(), hex.EncodeToString(make([]byte, 16)), "inv")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(h.dir, 0700); err != nil {
		t.Fatal(err)
	}
	req := Request{Directory: h.dir, ID: h.id, Command: tool.CommandRequest{InvocationID: h.inv}, Deadline: time.Now().Add(time.Second)}
	if err = Serve(req, io.Discard, runner(func(context.Context, tool.CommandRequest) (tool.CommandResult, error) {
		return tool.CommandResult{}, nil
	})); err != nil {
		t.Fatal(err)
	}
	got, err := h.Read()
	if err != nil || got.Status != tool.CommandInterrupted || got.ExitCode != nil {
		t.Fatal(got.Status, err)
	}
}
