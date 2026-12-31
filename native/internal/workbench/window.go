// Package workbench renders the desktop as a client of the session service.
// View state and signals live on the UI thread. Closing a window releases
// its connections and local shells, never the service's accepted work.
package workbench

import (
	"context"

	"github.com/afterlune/lune/native/internal/client"
	"github.com/afterlune/lune/native/internal/platform"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

type Window struct {
	size                             ui.Reader[ui.Size]
	tree                             *fileTree
	processes                        processes
	changeExecution                  string
	diffSeq                          uint64
	unified                          *ui.Signal[bool]
	shells                           *ui.Signal[[]*console]
	activeShell                      *ui.Signal[*console]
	termCount                        int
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
}

func New(bundle platform.Bundle, version, dir string) *Window {
	life, cancel := context.WithCancel(context.Background())
	return &Window{tree: newFileTree(), processes: newProcesses(), unified: ui.NewSignal(true), shells: ui.NewSignalFunc[[]*console](nil, nil), activeShell: ui.NewSignal[*console](nil), task: newTaskControls(), reading: newReading(), files: ui.NewSignalFunc[[]attachment](nil, nil), nav: newNavigation(), dialog: ui.NewSignal[*dialog](nil), profile: platform.Directory(), ready: ui.NewSignal(false), remote: ui.NewSignal(false), sending: ui.NewSignal(false), checking: ui.NewSignal(false),
		receipts: ui.NewSignalFunc[[]client.Receipt](nil, nil), drafts: map[string]draft{}, retry: map[string]submission{}, bundle: bundle, version: version, initial: dir, life: life, cancel: cancel,
		dir: ui.NewSignal(""), notice: ui.NewSignal(""), status: ui.NewSignal(""), selected: ui.NewSignal(""),
		sessions: ui.NewSignalFunc[[]client.Session](nil, nil), view: ui.NewSignal[*client.View](nil),
		rows: ui.NewSignalFunc[[]*message](nil, nil), input: ui.NewSignal(""),
		sidebar: ui.NewSignal(true), panel: ui.NewSignal(""), width: ui.NewSignal(float32(500)),
		changes: ui.NewSignal[*client.Changes](nil), file: ui.NewSignal(0),
	}
}

func (w *Window) Close() {
	w.cancel()
	if w.peer != nil {
		w.peer.Close()
	}
	w.closeShells()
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
