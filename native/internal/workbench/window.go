// Package workbench renders the desktop as a client of the session service.
// View state and signals live on the UI thread. Closing a window releases
// its connections and local shells, never the service's accepted work.
package workbench

import (
	"context"
	"path/filepath"

	"github.com/afterlune/lune/native/internal/client"
	"github.com/afterlune/lune/native/internal/platform"
	shell "github.com/afterlune/lune/native/internal/terminal"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/plugins/terminal"
	"github.com/egoist/mygo/ui"
)

type Window struct {
	ui                            *ui.Context
	bundle                        platform.Bundle
	version, initial              string
	life                          context.Context
	cancel                        context.CancelFunc
	workspace                     context.Context
	disconnect                    context.CancelFunc
	session                       context.Context
	detach                        context.CancelFunc
	peer                          *client.Client
	dir, notice, status, selected *ui.Signal[string]
	sessions                      *ui.Signal[[]client.Session]
	view                          *ui.Signal[*client.View]
	rows                          *ui.Signal[[]*message]
	input                         *ui.Signal[string]
	sidebar                       *ui.Signal[bool]
	panel                         *ui.Signal[string]
	width                         *ui.Signal[float32]
	changes                       *ui.Signal[*client.Changes]
	file                          *ui.Signal[int]
	term                          *ui.Signal[*terminal.Terminal]
}

func New(bundle platform.Bundle, version, dir string) *Window {
	life, cancel := context.WithCancel(context.Background())
	return &Window{bundle: bundle, version: version, initial: dir, life: life, cancel: cancel,
		dir: ui.NewSignal(""), notice: ui.NewSignal(""), status: ui.NewSignal(""), selected: ui.NewSignal(""),
		sessions: ui.NewSignalFunc[[]client.Session](nil, nil), view: ui.NewSignal[*client.View](nil),
		rows: ui.NewSignalFunc[[]*message](nil, nil), input: ui.NewSignal(""),
		sidebar: ui.NewSignal(true), panel: ui.NewSignal(""), width: ui.NewSignal(float32(500)),
		changes: ui.NewSignal[*client.Changes](nil), file: ui.NewSignal(0), term: ui.NewSignal[*terminal.Terminal](nil),
	}
}

func (w *Window) Close() {
	w.cancel()
	if w.peer != nil {
		w.peer.Close()
	}
	if term := w.term.Peek(); term != nil {
		term.Close()
	}
}

func (w *Window) choose() {
	paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{Directory: true, Title: "Open workspace"})
	if err != nil {
		w.notice.Set(err.Error())
		return
	}
	if len(paths) == 1 {
		w.open(paths[0])
	}
}

func (w *Window) open(dir string) {
	if w.disconnect != nil {
		w.disconnect()
	}
	if w.peer != nil {
		w.peer.Close()
		w.peer = nil
	}
	if t := w.term.Peek(); t != nil {
		t.Close()
		w.term.Set(nil)
	}
	w.panel.Set("")
	w.sessions.Set(nil)
	w.selected.Set("")
	w.view.Set(nil)
	w.rows.Set(nil)
	w.dir.Set(filepath.Clean(dir))
	w.status.Set("Connecting")
	w.notice.Set("")
	ctx, cancel := context.WithCancel(w.life)
	w.workspace, w.disconnect = ctx, cancel
	go func() {
		peer, err := client.DialLocal(ctx, w.bundle.Core, dir, w.version, nil)
		if peer != nil {
			go func() { <-ctx.Done(); peer.Close() }()
		}
		w.ui.Post(func() {
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				w.status.Set("Disconnected")
				w.notice.Set(err.Error())
				return
			}
			w.peer = peer
			w.status.Set("Connected")
			w.list()
		})
	}()
}

// request delivers the reply only to the workspace/session that requested
// it. A late response must never overwrite a newer selection.
func request[T any](w *Window, ctx context.Context, read func(context.Context, *client.Client) (T, error), apply func(T)) {
	peer := w.peer
	if peer == nil || ctx == nil || ctx.Err() != nil {
		return
	}
	go func() {
		result, err := read(ctx, peer)
		w.ui.Post(func() {
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				w.notice.Set(err.Error())
				return
			}
			apply(result)
		})
	}()
}

func (w *Window) list() {
	request(w, w.workspace, func(ctx context.Context, c *client.Client) ([]client.Session, error) {
		var items []client.Session
		err := c.Call(ctx, "session.list", client.Params{"limit": 100}, &items)
		return items, err
	}, func(items []client.Session) {
		w.sessions.Set(items)
		if len(items) > 0 && w.selected.Peek() == "" {
			w.selectSession(items[0].ID)
		}
	})
}
func (w *Window) selectSession(id string) {
	if w.detach != nil {
		w.detach()
	}
	ctx, cancel := context.WithCancel(w.workspace)
	w.session, w.detach = ctx, cancel
	w.selected.Set(id)
	w.notice.Set("")
	w.view.Set(nil)
	w.rows.Set(nil)
	w.changes.Set(nil)
	if id == "" {
		return
	}
	request(w, ctx, func(ctx context.Context, c *client.Client) (*client.View, error) {
		return client.LoadView(ctx, c, id, "", nil)
	}, func(v *client.View) {
		w.view.Set(v)
		w.rows.Set(messages(v))
		if w.panel.Peek() == "changes" {
			w.loadChanges()
		}
	})
}

func (w *Window) loadChanges() {
	id := w.selected.Peek()
	if id == "" {
		return
	}
	request(w, w.session, func(ctx context.Context, c *client.Client) (*client.Changes, error) {
		var files client.Changes
		err := c.Call(ctx, "turn.changes", client.Params{"sessionId": id, "limit": 8}, &files)
		return &files, err
	}, func(changes *client.Changes) { w.file.Set(0); w.changes.Set(changes) })
}

func (w *Window) toggle(panel string) {
	if w.panel.Peek() == panel {
		w.panel.Set("")
		return
	}
	switch panel {
	case "changes":
		w.loadChanges()
	case "terminal":
		if w.term.Peek() == nil {
			conn, err := shell.Open(w.bundle.PTY, w.dir.Peek())
			if err != nil {
				w.notice.Set(err.Error())
				return
			}
			t, err := terminal.New(terminal.Options{Conn: conn, NoClipboardWrite: true})
			if err != nil {
				conn.Close()
				w.notice.Set(err.Error())
				return
			}
			w.term.Set(t)
		}
	}
	w.panel.Set(panel)
}
