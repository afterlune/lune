//go:build linux && (amd64 || arm64)

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/afterlune/lune/app/extensions/sandbox/sandbox"
	"github.com/afterlune/lune/app/internal/host/tool"
	"github.com/charmbracelet/x/vt"
	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

func window(s tool.TerminalSize) *pty.Winsize {
	return &pty.Winsize{Rows: uint16(s.Rows), Cols: uint16(s.Cols)}
}

// Only this worker owns the master. Its lease can never be reacquired to
// restart this command, so a lost worker can never replay an input.
func (h Handle) terminal(ctx context.Context, r tool.CommandRequest, publish func(tool.TerminalScreen)) (tool.CommandResult, error) {
	var result tool.CommandResult
	size := *r.Terminal
	p := &r.Sandbox
	if !size.Valid() || r.Background || p.Network || !p.ReadOnlyWorkspace || p.HostReadOnly || p.PermissionMode != "workspace" || len(p.Grants) != 0 || len(p.CommandToolchainPaths) != 0 {
		return result, errors.New("terminal requires a private offline read-only workspace")
	}
	tmp, err := os.MkdirTemp("", "lune-tty-")
	if err != nil {
		return result, err
	}
	defer os.RemoveAll(tmp)
	p.TempDir = tmp
	p.CacheDir = ""
	p.HomeDir = ""
	master, slave, err := pty.Open()
	if err != nil {
		return result, err
	}
	defer master.Close()
	defer slave.Close()
	if err = pty.Setsize(master, window(size)); err != nil {
		return result, err
	}
	fd := int(master.Fd())
	if err = unix.SetNonblock(fd, true); err != nil {
		return result, err
	}
	dir, err := os.Open(h.dir)
	if err != nil {
		return result, err
	}
	defer dir.Close()
	listener, err := net.Listen("unix", controlPath(dir))
	if err != nil {
		return result, err
	}
	defer listener.Close()
	em := vt.NewEmulator(size.Cols, size.Rows)
	em.SetScrollbackSize(0)
	var mu sync.Mutex
	var screen tool.TerminalScreen
	update := func() {
		pos := em.CursorPosition()
		next := tool.TerminalScreen{TerminalSize: size, X: pos.X, Y: pos.Y, Alternate: em.IsAltScreen(), Text: strings.TrimRight(em.String(), "\n"), Revision: screen.Revision}
		if next != screen {
			next.Revision++
			screen = next
			publish(screen)
		}
	}
	// A silent program waiting for input still has a valid screen.
	update()
	// Drain the emulator's response pipe even when the child stops reading.
	answers := make(chan struct{})
	go func() {
		defer close(answers)
		var b [4096]byte
		for {
			n, e := em.Read(b[:])
			if e != nil {
				return
			}
			_, _ = unix.Write(fd, b[:n])
		}
	}()
	defer func() { em.Close(); <-answers }()
	seen := map[string]string{}
	apply := func(i Input) string {
		mu.Lock()
		defer mu.Unlock()
		if !i.Valid() || ctx.Err() != nil {
			return "invalid or expired terminal input"
		}
		if reply, exists := seen[i.Invocation]; exists {
			return reply
		}
		if i.Revision != screen.Revision {
			return "terminal changed; read the current screen"
		}
		seen[i.Invocation] = "unknown"
		if i.Resize != nil {
			if err := pty.Setsize(slave, window(*i.Resize)); err != nil {
				return "unknown"
			}
			size = *i.Resize
			em.Resize(size.Cols, size.Rows)
			update()
		} else if n, err := unix.Write(fd, []byte(i.Text)); err != nil || n != len(i.Text) {
			return "unknown"
		}
		seen[i.Invocation] = ""
		return ""
	}
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		for {
			c, e := listener.Accept()
			if e != nil {
				return
			}
			_ = c.SetDeadline(time.Now().Add(2 * time.Second))
			var i Input
			if json.NewDecoder(io.LimitReader(c, 32768)).Decode(&i) == nil {
				_ = json.NewEncoder(c).Encode(apply(i))
			}
			c.Close()
		}
	}()
	stop := make(chan struct{})
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		var buf [32768]byte
		for {
			n, e := unix.Read(fd, buf[:])
			if n > 0 {
				mu.Lock()
				_, _ = em.Write(buf[:n])
				update()
				mu.Unlock()
				continue
			}
			if e == unix.EINTR {
				continue
			}
			if e != unix.EAGAIN {
				return
			}
			select {
			case <-stop:
				return
			default:
			}
			_, _ = unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, 25)
		}
	}()
	err = sandbox.RunContext(ctx, r, slave)
	listener.Close()
	<-joined
	close(stop)
	<-drained
	mu.Lock()
	update()
	mu.Unlock()
	code := 0
	var exit *sandbox.ExitError
	if errors.As(err, &exit) {
		code = exit.Code
	} else if err != nil {
		return result, err
	}
	result.ExitCode = &code
	return result, err
}
