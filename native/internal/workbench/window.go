// Package workbench renders the desktop as a client of the session service.
// View state and signals live on the UI thread. Closing a window releases
// its connections and local shells, never the service's accepted work.
package workbench

import (
	"context"

	"github.com/afterlune/lune/native/internal/client"
	"github.com/afterlune/lune/native/internal/platform"
	shell "github.com/afterlune/lune/native/internal/terminal"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/plugins/terminal"
	"github.com/egoist/mygo/ui"
)

type Window struct {
	task                             taskControls
	reading                          reading
	byCall                           map[string]*message
	files                            *ui.Signal[[]attachment]
	composerInput                    *ui.TextAreaElement
	nav                              navigation
	dialog                           *ui.Signal[*dialog]
	profile, scope                   string
	target                           target
	link                             context.Context
	closeLink                        context.CancelFunc
	ready, remote, sending, checking *ui.Signal[bool]
	journal                          client.Journal
	receipts                         *ui.Signal[[]client.Receipt]
	draftKey                         string
	retry                            map[string]submission
	drafts                           map[string]draft
	subscription                     *client.Subscription
	stream                           *answer
	ui                               *ui.Context
	bundle                           platform.Bundle
	version, initial                 string
	life                             context.Context
	cancel                           context.CancelFunc
	workspace                        context.Context
	disconnect                       context.CancelFunc
	session                          context.Context
	detach                           context.CancelFunc
	peer                             *client.Client
	dir, notice, status, selected    *ui.Signal[string]
	sessions                         *ui.Signal[[]client.Session]
	view                             *ui.Signal[*client.View]
	rows                             *ui.Signal[[]*message]
	input                            *ui.Signal[string]
	sidebar                          *ui.Signal[bool]
	panel                            *ui.Signal[string]
	width                            *ui.Signal[float32]
	changes                          *ui.Signal[*client.Changes]
	file                             *ui.Signal[int]
	term                             *ui.Signal[*terminal.Terminal]
}

func New(bundle platform.Bundle, version, dir string) *Window {
	life, cancel := context.WithCancel(context.Background())
	return &Window{task: newTaskControls(), reading: newReading(), files: ui.NewSignalFunc[[]attachment](nil, nil), nav: newNavigation(), dialog: ui.NewSignal[*dialog](nil), profile: platform.Directory(), ready: ui.NewSignal(false), remote: ui.NewSignal(false), sending: ui.NewSignal(false), checking: ui.NewSignal(false),
		receipts: ui.NewSignalFunc[[]client.Receipt](nil, nil), drafts: map[string]draft{}, retry: map[string]submission{}, bundle: bundle, version: version, initial: dir, life: life, cancel: cancel,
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

// request delivers the reply only to the workspace/session that requested
// it. A late response must never overwrite a newer selection.
func request[T any](w *Window, ctx context.Context, read func(context.Context, *client.Client) (T, error), apply func(T)) {
	peer := w.peer
	if peer == nil || ctx == nil || ctx.Err() != nil {
		return
	}
	go func() {
		result, err := read(ctx, peer)
		w.post(ctx, func() {
			if err != nil {
				w.notice.Set(err.Error())
				return
			}
			apply(result)
		})
	}()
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
		if w.target.endpoint != "" {
			return
		}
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
