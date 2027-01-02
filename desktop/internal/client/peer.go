// Package client implements Runtime Protocol v1. Core alone owns execution,
// authorization, history, and retry decisions.
package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"sync"
	"time"

	"github.com/afterlune/lune/app/extensions/workspacereview"
	"github.com/afterlune/lune/app/local"
)

const MaxFrame = 32 << 20

var ErrDisconnected = errors.New("runtime connection closed")

type Params = map[string]any
type Hello struct {
	ProtocolVersion  string
	WorkspaceKey     string
	WorkspaceBinding string
	Capabilities     []string
	PermissionMode   string
	MaxMessageBytes  int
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

// Detach waits for the embedded host to release its workspace reference.
// Regular window teardown only needs Close and never blocks the UI thread.
func (c *Client) Detach(ctx context.Context) error {
	c.Close()
	if p, ok := c.transport.(embedded); ok {
		select {
		case <-p.Done():
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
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
	if c.Hello.ProtocolVersion != "1" || c.Hello.WorkspaceKey == "" || c.Hello.WorkspaceBinding == "" {
		c.Close()
		return nil, errors.New("unsupported Lune runtime")
	}
	return c, nil
}

// Workspace is unavailable for remote peers, regardless of advertised capabilities.
func (c *Client) Workspace() *workspacereview.Workspace {
	if c != nil {
		if e, ok := c.transport.(embedded); ok {
			return e.Workspace
		}
	}
	return nil
}

// Local exposes native workspace operations only on an embedded connection.
func (c *Client) Local() *local.Session {
	if c != nil {
		if e, ok := c.transport.(embedded); ok {
			return e.Session
		}
	}
	return nil
}

type embedded struct{ *local.Session }

func (p embedded) write(b []byte) error  { return p.Send(b) }
func (p embedded) read() ([]byte, error) { return p.Receive() }
func (p embedded) close()                { p.Close() }

// StartLocal opens only the explicitly requested workspace during native
// startup. Its one consumer performs the normal handshake on attachment.
func StartLocal(host *local.Host, dir string) func(context.Context, string) (*Client, error) {
	open := sync.OnceValues(func() (*local.Session, error) { return host.Connect(context.Background(), dir) })
	go open()
	return func(ctx context.Context, version string) (*Client, error) {
		s, err := open()
		if err != nil {
			return nil, err
		}
		return connect(ctx, embedded{s}, version)
	}
}

func DialLocal(ctx context.Context, host *local.Host, dir, version string) (*Client, error) {
	if host == nil {
		return nil, errors.New("local runtime unavailable")
	}
	session, err := host.Connect(ctx, dir)
	if err != nil {
		return nil, err
	}
	return connect(ctx, embedded{session}, version)
}
