// Package client implements Runtime Protocol v1. Core alone owns execution,
// authorization, history, and retry decisions.
package client

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sync"
	"time"

	"github.com/afterlune/lune/desktop/internal/platform"
)

const MaxFrame = 32 << 20

var ErrDisconnected = errors.New("runtime connection closed")

type Params = map[string]any
type Hello struct {
	ProtocolVersion string
	WorkspaceKey    string
	Capabilities    []string
	PermissionMode  string
	MaxMessageBytes int
}
type RPCError struct {
	Code    int
	Message string
	Data    json.RawMessage
}

func (e *RPCError) Error() string { return e.Message }

type packet struct {
	JSONRPC string
	ID      uint64
	Method  string
	Params  json.RawMessage
	Result  json.RawMessage
	Error   *RPCError
}
type wire interface {
	read() ([]byte, error)
	write([]byte) error
	close()
}

type Client struct {
	Hello     Hello
	transport wire
	done      chan struct{}
	writes    chan []byte
	mu        sync.Mutex
	next      uint64
	pending   map[uint64]chan packet
	inboxes   map[string]*inbox
}

func (c *Client) Done() <-chan struct{} { return c.done }

func (c *Client) Close() {
	c.mu.Lock()
	if c.pending == nil {
		c.mu.Unlock()
		return
	}
	c.pending = nil
	close(c.done)
	c.mu.Unlock()
	c.transport.close()
}

func (c *Client) readLoop() {
	defer c.Close()
	for {
		data, err := c.transport.read()
		if err != nil || len(data) > MaxFrame {
			return
		}
		var p packet
		if json.Unmarshal(data, &p) != nil || p.JSONRPC != "2.0" {
			return
		}
		if p.Method != "" {
			if p.Method == "runtime.event" && c.route(p.Params) != nil {
				return
			}
			continue
		}
		c.mu.Lock()
		reply := c.pending[p.ID]
		c.mu.Unlock()
		if reply != nil {
			select {
			case reply <- p:
			default:
			}
		}
	}
}

// Call never replays an ambiguous write. Mutations use the service's own
// submission identity for reconciliation after a timeout.
func (c *Client) Call(ctx context.Context, method string, params any, dst any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	timeout := 30 * time.Second
	if method == "session.compact" {
		timeout = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ch := make(chan packet, 1)
	c.mu.Lock()
	if c.pending == nil {
		c.mu.Unlock()
		return ErrDisconnected
	}
	c.next++
	id := c.next
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() { c.mu.Lock(); delete(c.pending, id); c.mu.Unlock() }()
	if params == nil {
		params = Params{}
	}
	raw, err := json.Marshal(Params{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(raw) > MaxFrame {
		return errors.New("message exceeds transport limit")
	}
	select {
	case <-c.done:
		return ErrDisconnected
	case <-ctx.Done():
		return ctx.Err()
	case c.writes <- raw:
	}
	select {
	case <-c.done:
		return ErrDisconnected
	case <-ctx.Done():
		return ctx.Err()
	case p := <-ch:
		if p.Error != nil {
			return p.Error
		}
		if dst == nil {
			return nil
		}
		if err := json.Unmarshal(p.Result, dst); err != nil {
			return fmt.Errorf("invalid %s response: %w", method, err)
		}
		return nil
	}
}

func connect(ctx context.Context, w wire, version string) (*Client, error) {
	c := &Client{transport: w, inboxes: make(map[string]*inbox), done: make(chan struct{}), writes: make(chan []byte), pending: make(map[uint64]chan packet)}
	go c.readLoop()
	go func() {
		defer c.Close()
		for {
			select {
			case <-c.done:
				return
			case b := <-c.writes:
				if w.write(b) != nil {
					return
				}
			}
		}
	}()
	if err := c.Call(ctx, "runtime.hello", Params{"clientName": "Lune Desktop", "clientVersion": version}, &c.Hello); err != nil {
		c.Close()
		return nil, err
	}
	if c.Hello.ProtocolVersion != "1" || c.Hello.WorkspaceKey == "" {
		c.Close()
		return nil, errors.New("unsupported Lune runtime")
	}
	return c, nil
}

type pipe struct {
	child   *platform.Process
	scanner *bufio.Scanner
}

func (p *pipe) write(b []byte) error { _, err := p.child.In.Write(append(b, '\n')); return err }
func (p *pipe) read() ([]byte, error) {
	if p.scanner.Scan() {
		return p.scanner.Bytes(), nil
	}
	return nil, io.EOF
}
func (p *pipe) close() {
	p.child.Stop(12 * time.Second)
}

func DialLocal(ctx context.Context, exe, dir, version string) (*Client, error) {
	if !filepath.IsAbs(exe) || !filepath.IsAbs(dir) {
		return nil, errors.New("expected absolute paths")
	}
	child, err := platform.Start(exe, "local", dir)
	if err != nil {
		return nil, err
	}
	s := bufio.NewScanner(child.Out)
	s.Buffer(make([]byte, 64<<10), MaxFrame+1)
	return connect(ctx, &pipe{child: child, scanner: s}, version)
}
