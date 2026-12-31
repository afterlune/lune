// Package workbench renders the desktop as a client of the session service.
// View state and signals live on the UI thread. Closing a window releases
// its connections and local shells, never the service's accepted work.
package workbench

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/afterlune/lune/desktop/internal/client"
	"github.com/afterlune/lune/desktop/internal/platform"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

type Window struct {
	ui                        *ui.Context
	size                      ui.Reader[ui.Size]
	bundle                    platform.Bundle
	version, initial, profile string
	desktop                   desktop
	dialog                    *ui.Signal[*dialog]
	life                      context.Context
	cancel                    context.CancelFunc

	target                           target
	scope                            string
	remoteProfiles                   platform.Profiles
	credentials                      map[string]string
	remotes                          []platform.Remote
	credentialWarning                *ui.Signal[string]
	workspace                        context.Context
	disconnect                       context.CancelFunc
	link                             context.Context
	closeLink                        context.CancelFunc
	session                          context.Context
	detach                           context.CancelFunc
	peer                             *client.Client
	subscription                     *client.Subscription
	ready, remote, sending, checking *ui.Signal[bool]
	dir, notice, status, selected    *ui.Signal[string]
	sessions                         *ui.Signal[[]client.Session]
	view                             *ui.Signal[*client.View]
	selection                        selection
	task                             taskControls

	journal       client.Journal
	receipts      *ui.Signal[[]client.Receipt]
	retry         map[string]submission
	draftKey      string
	drafts        map[string]draft
	composerInput *ui.TextAreaElement
	input         *ui.Signal[string]
	files         *ui.Signal[[]attachment]
	suggestions   *ui.Signal[[]action]
	suggestIndex  *ui.Signal[int]

	reading reading
	byCall  map[string]*message
	stream  *answer
	rows    *ui.Signal[[]*message]

	nav             navigation
	sidebar         *ui.Signal[bool]
	panel           *ui.Signal[string]
	width           *ui.Signal[float32]
	tree            *fileTree
	processes       processes
	changeExecution string
	diffSeq         uint64
	unified         *ui.Signal[bool]
	changes         *ui.Signal[*client.Changes]
	file            *ui.Signal[int]
	shells          *ui.Signal[[]*console]
	activeShell     *ui.Signal[*console]
	termCount       int
}

func New(bundle platform.Bundle, version, dir string) *Window {
	life, cancel := context.WithCancel(context.Background())
	return &Window{
		bundle: bundle, version: version, initial: dir, profile: platform.Directory(),
		desktop: newDesktop(), dialog: ui.NewSignal[*dialog](nil), life: life, cancel: cancel,
		credentials: map[string]string{}, credentialWarning: ui.NewSignal(""),
		ready: ui.NewSignal(false), remote: ui.NewSignal(false), sending: ui.NewSignal(false), checking: ui.NewSignal(false),
		dir: ui.NewSignal(""), notice: ui.NewSignal(""), status: ui.NewSignal(""), selected: ui.NewSignal(""),
		sessions: ui.NewSignalFunc[[]client.Session](nil, nil), view: ui.NewSignal[*client.View](nil),
		selection: newSelection(), task: newTaskControls(),
		receipts: ui.NewSignalFunc[[]client.Receipt](nil, nil),
		retry:    map[string]submission{}, drafts: map[string]draft{}, input: ui.NewSignal(""),
		files:       ui.NewSignalFunc[[]attachment](nil, nil),
		suggestions: ui.NewSignalFunc[[]action](nil, slices.Equal), suggestIndex: ui.NewSignal(0),
		reading: newReading(), rows: ui.NewSignalFunc[[]*message](nil, slices.Equal),
		nav: newNavigation(), sidebar: ui.NewSignal(true), panel: ui.NewSignal(""), width: ui.NewSignal(float32(500)),
		tree: newFileTree(), processes: newProcesses(), unified: ui.NewSignal(true),
		changes: ui.NewSignal[*client.Changes](nil), file: ui.NewSignal(0),
		shells: ui.NewSignalFunc[[]*console](nil, nil), activeShell: ui.NewSignal[*console](nil),
	}
}

func (w *Window) Close() {
	w.cancel()
	if w.peer != nil {
		w.peer.Close()
	}
	w.closeShells()
}

func (w *Window) openPath() {
	draft := ui.NewSignal(w.target.dir)
	open := func() {
		dir := strings.TrimSpace(draft.Peek())
		if !filepath.IsAbs(dir) {
			w.task.errorText.Set(tr("Enter an absolute folder path."))
			return
		}
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			w.task.errorText.Set(tr("Cannot open this folder."))
			return
		}
		w.open(dir)
	}
	w.show(tr("Open workspace"), 540, func() {
		ui.TextInput(draft).OnSubmit(open).Label(tr("Workspace path")).Focus()
		ui.PrimaryButton(tr("Open")).OnClick(open)
	})
}

func (w *Window) choose() {
	paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{Directory: true, Title: tr("Open workspace")})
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
