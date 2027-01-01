// Package terminal adapts the private lune-pty helper to MyGo's terminal.Conn.
// A shell belongs to the window, never to an agent or a remote workspace.
package terminal

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"sync"
	"time"

	"github.com/afterlune/lune/desktop/internal/platform"
)

type Conn struct {
	child *platform.Process

	out       *bufio.Scanner
	remaining []byte
	writeMu   sync.Mutex
}

func Open(helper, dir string) (*Conn, error) { return OpenShell(helper, dir, "") }
func OpenShell(helper, dir, shell string) (*Conn, error) {
	if !filepath.IsAbs(dir) || !filepath.IsAbs(helper) {
		return nil, errors.New("a local workspace is required")
	}
	args := []string{"--cwd", dir}
	if shell != "" {
		if !filepath.IsAbs(shell) {
			return nil, errors.New("shell must be an absolute path")
		}
		args = append(args, "--shell", shell)
	}
	child, err := platform.Start(helper, args...)
	if err != nil {
		return nil, err
	}
	return &Conn{child: child, out: bufio.NewScanner(child.Out)}, nil
}
func (c *Conn) Read(dst []byte) (int, error) {
	for len(c.remaining) == 0 {
		if !c.out.Scan() {
			if err := c.out.Err(); err != nil {
				return 0, err
			}
			return 0, io.EOF
		}
		var msg struct {
			Type    string
			Data    []byte
			Message string
		}
		if err := json.Unmarshal(c.out.Bytes(), &msg); err != nil {
			return 0, err
		}
		switch msg.Type {
		case "data":
			c.remaining = msg.Data
		case "exit":
			return 0, io.EOF
		case "error":
			return 0, errors.New(msg.Message)
		default:
			return 0, errors.New("invalid terminal frame")
		}
	}
	n := copy(dst, c.remaining)
	c.remaining = c.remaining[n:]
	return n, nil
}

func (c *Conn) Write(src []byte) (n int, err error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	enc := json.NewEncoder(c.child.In)
	for len(src) > 0 {
		chunk := src[:min(len(src), 64<<10)]
		if err = enc.Encode(map[string]any{"type": "data", "data": chunk}); err != nil {
			return n, err
		}
		n += len(chunk)
		src = src[len(chunk):]
	}
	return n, nil
}
func (c *Conn) Resize(cols, rows int) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return json.NewEncoder(c.child.In).Encode(map[string]any{"type": "resize", "cols": min(500, max(20, cols)), "rows": min(200, max(5, rows))})
}
func (c *Conn) Close() error {
	c.child.Stop(3 * time.Second)
	return nil
}
