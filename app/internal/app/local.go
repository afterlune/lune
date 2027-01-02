package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/afterlune/lune/app/extensions/workspacereview"
	"github.com/afterlune/lune/app/internal/bootstrap"
	"github.com/afterlune/lune/app/internal/modelauth"
	"github.com/afterlune/lune/app/internal/settings"
)

// LocalHost owns workspaces for one embedded application. It never listens
// on a socket. Closing a client stops delivery, not previously accepted work.
type LocalHost struct {
	closeOnce sync.Once
	closeErr  error
	spaces    *workspaceHost
	ctx       context.Context
	cancel    context.CancelFunc
	mu        sync.Mutex
	users     sync.WaitGroup
}

// OpenLocal uses packaged executables selected by the application.
func OpenLocal(sandbox, engram string) (*LocalHost, error) {
	for _, path := range []string{sandbox, engram} {
		if !filepath.IsAbs(path) {
			return nil, errors.New("expected absolute application helper path")
		}
		if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
			return nil, errors.New("missing packaged application helper")
		}
	}
	store, err := settings.OpenUser()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &LocalHost{ctx: ctx, cancel: cancel, spaces: &workspaceHost{
		store: store, accounts: modelauth.New(store), diagnostics: io.Discard,
		sharedState: true, terminalPreferences: true, embedded: true, sandboxHelper: sandbox, engramPath: engram,
	}}, nil
}

func (h *LocalHost) acquire() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.ctx.Err(); err != nil {
		return err
	}
	h.users.Add(1)
	return nil
}

// LocalSession carries bounded Runtime Protocol messages over Go channels.
type LocalSession struct {
	owner *LocalHost
	entry *webWorkspaceEntry
	// Workspace is a local desktop capability. It is never exposed on the wire.
	Workspace *workspacereview.Workspace
	// LastSessionID is the saved selection at connect time. The desktop can
	// restore it without synchronizing every other workspace first.
	LastSessionID     string
	requests, replies chan []byte
	ctx               context.Context
	cancel            context.CancelFunc
	done              chan struct{}
}

// Connect opens one workspace without transferring ownership of its tasks to the view.
func (h *LocalHost) Connect(ctx context.Context, path string) (*LocalSession, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(path) {
		return nil, errors.New("expected absolute workspace path")
	}
	if err := h.acquire(); err != nil {
		return nil, err
	}
	w := h.spaces
	w.lifecycleMu.Lock()
	ws, e, err := w.openLocked(path, true)
	var record settings.WorkspaceRecord
	if err == nil {
		record, _, err = w.store.WorkspaceByID(ws.ID)
	}
	if err == nil {
		e.attached++
	}
	w.lifecycleMu.Unlock()
	if err != nil {
		h.users.Done()
		return nil, err
	}
	run, cancel := context.WithCancel(h.ctx)
	session := &LocalSession{owner: h, entry: e, LastSessionID: record.LastSessionID, Workspace: workspacereview.NewWorkspace(e.core.Workspace(), e.core.StateDir(), e.info), ctx: run, cancel: cancel, requests: make(chan []byte), replies: make(chan []byte), done: make(chan struct{})}
	go func() {
		defer h.users.Done()
		defer close(session.done)
		defer cancel()
		e.host.ServeLocal(run, session.requests, session.replies)
		w.lifecycleMu.Lock()
		e.attached--
		w.lifecycleMu.Unlock()
	}()
	return session, nil
}

// Send submits one frame, or reports disconnection without replaying it.
func (p *LocalSession) Send(b []byte) error {
	select {
	case <-p.ctx.Done():
		return io.ErrClosedPipe
	case p.requests <- b:
		return nil
	}
}

// Receive waits for the next response or event.
func (p *LocalSession) Receive() ([]byte, error) {
	select {
	case <-p.ctx.Done():
		return nil, io.EOF
	case data := <-p.replies:
		return data, nil
	}
}

// Close detaches this client. Done closes after all subscriptions are released.
func (p *LocalSession) Close()                { p.cancel() }
func (p *LocalSession) Done() <-chan struct{} { return p.done }

func (h *LocalHost) beginRequest(ctx context.Context) (context.Context, func(), error) {
	if err := h.acquire(); err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	stop := context.AfterFunc(h.ctx, cancel)
	done := func() { stop(); cancel(); h.users.Done() }
	if err := ctx.Err(); err != nil {
		done()
		return nil, nil, err
	}
	return ctx, done, nil
}

// Workspaces returns detached workspace and session records in last-opened
// order. Synchronizing the index must not open a dormant workspace.
func (h *LocalHost) Workspaces(ctx context.Context) ([]settings.WorkspaceRecord, error) {
	ctx, done, err := h.beginRequest(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	w := h.spaces
	w.lifecycleMu.Lock()
	defer w.lifecycleMu.Unlock()
	spaces, err := w.store.ListWorkspaces(true)
	if err != nil {
		return nil, errors.New("workspace index unavailable")
	}
	for i := range spaces {
		sp := &spaces[i]
		if entry := w.entries[sp.ID]; entry != nil {
			sp.Sessions, err = w.syncEntrySessions(ctx, entry)
		} else {
			sp.Sessions, err = w.store.ListWorkspaceSessions(sp.ID, true)
		}
		if err != nil {
			return nil, errors.New("workspace index unavailable")
		}
	}
	if _, err := localResponse(spaces); err != nil {
		return nil, err
	}
	return spaces, nil
}

// Use the same encoded byte budget for typed records and settings responses.
func localResponse(value any) ([]byte, error) {
	data, err := json.Marshal(value)
	if err != nil || len(data) > 8<<20 {
		return nil, errors.New("invalid or oversized local response")
	}
	return data, nil
}

// Request handles settings and workspace actions using the shared web handlers.
func (h *LocalHost) Request(ctx context.Context, method string, params, out any) error {
	ctx, done, err := h.beginRequest(ctx)
	if err != nil {
		return err
	}
	defer done()
	raw, err := json.Marshal(params)
	var input workspaceRequest
	if err != nil || len(raw) > 2<<20 || json.Unmarshal(raw, &input) != nil {
		return errors.New("invalid or oversized local request")
	}
	var result any
	w := h.spaces
	switch method {
	case "model/source":
		// Only an embedded application can inspect local account provenance.
		if !filepath.IsAbs(input.Scope) {
			return errors.New("local workspace required")
		}
		result, err = modelSource(ctx, w.store, w.accounts, input.Scope, input.Name)
	case "config/get", "config/import", "config/save", "config/reset", "providers/models", "providers/test", "workspaces/active-session", "workspaces/permission", "close-workspace":
		result, err = w.request(ctx, method, input)
	default:
		return errUnknownMethod
	}
	if errors.Is(err, settings.ErrConfigConflict) {
		return err
	}
	if err != nil {
		return errors.New("local request failed · check configuration and workspace")
	}
	if out == nil {
		return nil
	}
	data, err := localResponse(result)
	if err != nil {
		return err
	}
	if json.Unmarshal(data, out) != nil {
		return errors.New("invalid or oversized local response")
	}
	return nil
}

// Close ends client admission and lets work owned by this process finish.
// Cancellation requests a durable shutdown instead of losing the queue.
func (h *LocalHost) Close(ctx context.Context) error {
	h.closeOnce.Do(func() { h.closeErr = h.drain(ctx) })
	return h.closeErr
}

func (h *LocalHost) drain(ctx context.Context) error {
	h.mu.Lock()
	h.cancel()
	h.mu.Unlock()
	h.users.Wait()
	w := h.spaces
	w.lifecycleMu.Lock()
	entries := make([]*webWorkspaceEntry, 0, len(w.entries))
	for _, e := range w.entries {
		entries = append(entries, e)
	}
	w.lifecycleMu.Unlock()
	var err error
	for _, e := range entries {
		err = errors.Join(err, waitForOwnedWork(ctx, e.mcp))
	}
	cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return errors.Join(err, w.shutdown(cleanup), w.store.Close())
}

func waitForOwnedWork(ctx context.Context, rt *bootstrap.Runtime) error {
	if rt == nil {
		return nil
	}
	if err := rt.WaitForIdle(ctx); err != nil {
		return err
	}
	if rt.Commands == nil {
		return nil
	}
	if err := rt.Commands.Drain(ctx); err != nil {
		return err
	}
	return rt.WaitForIdle(ctx)
}
