package platform

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

// Process owns both pipe ends exposed to the UI. Wait can reap the child
// as soon as it exits without closing a reader's last buffered response.
type Process struct {
	In, Out *os.File
	Done    chan struct{}
	cmd     *exec.Cmd
	once    sync.Once
}

// Success reports the process status after Done closes.
func (p *Process) Success() bool { return p.cmd.ProcessState != nil && p.cmd.ProcessState.Success() }

func Start(exe string, args ...string) (*Process, error) {
	if !filepath.IsAbs(exe) {
		return nil, errors.New("expected absolute helper path")
	}
	cmd := exec.Command(exe, args...)
	hideConsole(cmd)
	stdin, in, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer stdin.Close()
	out, stdout, err := os.Pipe()
	if err != nil {
		in.Close()
		return nil, err
	}
	defer stdout.Close()
	cmd.Stdin, cmd.Stdout = stdin, stdout
	if err = cmd.Start(); err != nil {
		in.Close()
		out.Close()
		return nil, err
	}
	p := &Process{In: in, Out: out, Done: make(chan struct{}), cmd: cmd}
	go func() { _ = cmd.Wait(); close(p.Done) }()
	return p, nil
}

// Stop closes stdin to ask the helper to release its connection. Only the
// proxy belongs to this window. The local service owns accepted turns.
func (p *Process) Stop(grace time.Duration) {
	p.once.Do(func() {
		p.In.Close()
		p.Out.Close()
		go func() {
			select {
			case <-p.Done:
			case <-time.After(grace):
				_ = p.cmd.Process.Kill()
			}
		}()
	})
}
