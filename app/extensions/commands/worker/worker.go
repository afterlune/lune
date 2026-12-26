// Package worker runs one authorized command independently of its submitting
// host. Only the worker may start a process. Interactive input stays bound to the original worker.
package worker

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/afterlune/lune/app/internal/filelock"
	"github.com/afterlune/lune/app/internal/host/tool"
)

const OutputLimit = 1 << 20

type Request struct {
	Directory string
	ID        string
	Deadline  time.Time
	Command   tool.CommandRequest
}

// Launcher starts a trusted executable with a private input pipe. It returns
// after ownership or a definitive failure. Wrap tool.ErrOutcomeUnknown if
// the process may have started but the acknowledgement was lost.
type Launcher interface {
	LaunchWorker(context.Context, Request) error
}

type Snapshot struct {
	Screen         *tool.TerminalScreen
	ID, Invocation string
	End            int64
	Tail           []byte
	Status         tool.CommandStatus
	ExitCode       *int
	Error          string
}

type Handle struct{ dir, id, inv string }

func Open(root, id, inv string) (Handle, error) {
	if data, err := hex.DecodeString(id); err != nil || len(data) != 16 || !filepath.IsAbs(root) || inv == "" {
		return Handle{}, errors.New("invalid command worker identity")
	}
	return Handle{filepath.Join(root, id), id, inv}, nil
}

func (h Handle) Start(ctx context.Context, launcher Launcher, cmd tool.CommandRequest) error {
	if cmd.InvocationID != h.inv {
		return errors.New("command invocation changed")
	}
	if err := os.MkdirAll(filepath.Dir(h.dir), 0700); err != nil {
		return err
	}
	// An existing directory cannot be reused, including after a crash.
	if err := os.Mkdir(h.dir, 0700); err != nil {
		return err
	}
	deadline, _ := ctx.Deadline()
	return launcher.LaunchWorker(ctx, Request{h.dir, h.id, deadline, cmd})
}

func (h Handle) stopPath() string { return filepath.Join(h.dir, "stop") }
func (h Handle) Stop() error      { return os.WriteFile(h.stopPath(), nil, 0600) }
func (h Handle) lock() (*filelock.FileLock, error) {
	return filelock.AcquireFileLock(filepath.Join(h.dir, "lease"))
}

// Remove only after the terminal record was durably stored by the host.
func (h Handle) Forget() error {
	l, err := filelock.AcquireFileLockWithTimeout(filepath.Join(h.dir, "lease"), time.Second)
	if err != nil {
		return err
	}
	if err = l.Close(); err != nil {
		return err
	}
	for _, name := range []string{"state", "stop", "lease", "pending", "control"} {
		if err = os.Remove(filepath.Join(h.dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return os.Remove(h.dir)
}

var ErrStarting = errors.New("command worker is acquiring ownership")

// ErrLost is conclusive only when no worker holds the lease. A bad read
// by itself says nothing about whether the command is still executing.
var ErrLost = errors.New("command worker has no confirmed outcome")
var ErrUnverified = errors.New("command worker state unavailable while lease is held")

func (h Handle) Read() (Snapshot, error) { return h.read(false, 0) }

// Takeover fences a late start after lease loss. Reject snapshots behind
// an output cursor already published by this owner.
func (h Handle) Takeover(minEnd int64) (Snapshot, error) { return h.read(true, minEnd) }

func (h Handle) read(fence bool, minEnd int64) (Snapshot, error) {
	var s Snapshot
	l, err := h.lock()
	if err == nil {
		defer l.Close()
	} else if !errors.Is(err, filelock.ErrFileLockInUse) {
		if errors.Is(err, os.ErrNotExist) {
			return s, ErrLost
		}
		return s, err
	}
	data, err := os.ReadFile(filepath.Join(h.dir, "state"))
	if errors.Is(err, os.ErrNotExist) {
		if l == nil {
			return s, ErrStarting
		}
		if fence {
			// Fence a late start if the host died between dispatch and the ready byte.
			if err = h.Stop(); err != nil {
				return s, err
			}
		}
		return s, ErrLost
	}
	if err != nil {
		return s, err
	}
	valid := json.Unmarshal(data, &s) == nil && s.ID == h.id && s.Invocation == h.inv && s.End >= minEnd && s.End >= int64(len(s.Tail)) && len(s.Tail) <= OutputLimit
	switch s.Status {
	case tool.CommandRunning:
		if l != nil {
			return Snapshot{}, ErrLost
		}
	case tool.CommandSucceeded, tool.CommandCancelled, tool.CommandTimedOut, tool.CommandFailed:
	default:
		valid = false
	}
	if !valid {
		if l == nil {
			return Snapshot{}, ErrUnverified
		}
		return Snapshot{}, ErrLost
	}
	return s, nil
}

func (h Handle) save(s Snapshot) error {
	path := filepath.Join(h.dir, "pending")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	err = json.NewEncoder(f).Encode(s)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err = os.Rename(path, filepath.Join(h.dir, "state")); err != nil {
		return err
	}
	return syncDir(h.dir)
}

// Serve owns all OS process handles. Closing the launch pipe is not a stop.
func Serve(req Request, ready io.Writer, executor tool.CommandExecutor) error {
	h, err := Open(filepath.Dir(req.Directory), req.ID, req.Command.InvocationID)
	if err != nil || h.dir != req.Directory {
		return errors.New("invalid worker directory")
	}
	l, err := h.lock()
	if err != nil {
		return err
	}
	defer l.Close()
	for _, path := range []string{h.stopPath(), filepath.Join(h.dir, "state")} {
		if _, err = os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return errors.New("command already claimed or stopped")
		}
	}
	state := Snapshot{ID: h.id, Invocation: h.inv, Status: tool.CommandRunning}
	if err = h.save(state); err != nil {
		return err
	}
	// The original host may already have exited. A committed claim is sufficient.
	_, _ = ready.Write([]byte{1})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if !req.Deadline.IsZero() {
		bounded, stop := context.WithDeadline(ctx, req.Deadline)
		defer stop()
		ctx = bounded
	}
	var mu sync.Mutex
	var saveErr error
	req.Command.OnOutput = func(data []byte) error {
		mu.Lock()
		defer mu.Unlock()
		state.End += int64(len(data))
		if len(data) > OutputLimit {
			data = data[len(data)-OutputLimit:]
		}
		state.Tail = append(state.Tail, data...)
		if len(state.Tail) > OutputLimit {
			state.Tail = state.Tail[len(state.Tail)-OutputLimit:]
		}
		return ctx.Err()
	}
	done := make(chan struct{})
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		var last int64
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				if _, err := os.Stat(h.stopPath()); !errors.Is(err, os.ErrNotExist) {
					cancel()
					return
				}
				mu.Lock()
				if last != state.End {
					saveErr = h.save(state)
					last = state.End
				}
				mu.Unlock()
				if saveErr != nil {
					cancel()
					return
				}
			}
		}
	}()
	var result tool.CommandResult
	var runErr error
	if req.Command.Terminal != nil {
		result, runErr = h.terminal(ctx, req.Command, func(screen tool.TerminalScreen) {
			mu.Lock()
			defer mu.Unlock()
			state.Screen = &screen
			state.End = int64(screen.Revision)
		})
	} else {
		result, runErr = executor.Execute(ctx, req.Command)
	}
	close(done)
	<-joined
	if saveErr != nil {
		return fmt.Errorf("persist worker progress: %w", saveErr)
	}
	if state.End == 0 && result.Output != "" {
		_ = req.Command.OnOutput([]byte(result.Output))
	}
	state.ExitCode = result.ExitCode
	if runErr != nil {
		state.Error = runErr.Error()
	}
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		state.Status = tool.CommandTimedOut
	case ctx.Err() != nil:
		state.Status = tool.CommandCancelled
	case runErr != nil || result.ExitCode != nil && *result.ExitCode != 0:
		state.Status = tool.CommandFailed
	default:
		state.Status = tool.CommandSucceeded
	}
	return h.save(state)
}
