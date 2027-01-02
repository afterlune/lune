package workbench

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"time"

	"github.com/afterlune/lune/desktop/internal/client"
)

// A remote name is only a label. Never treat it as a local filesystem path.
type target struct {
	dir, name, endpoint, token string
	// nil restores the previous session. An explicit empty ID opens a draft.
	initialSession  *string
	reveal          turnLink
	includeArchived bool
	binding         string
	onSelection     func()
}

func (t target) label() string {
	if t.endpoint != "" {
		if t.name != "" {
			return t.name
		}
		return t.endpoint
	}
	return t.dir
}

func (w *Window) open(dir string) { w.connect(target{dir: filepath.Clean(dir)}) }
func (w *Window) leave() {
	w.dismiss()
	w.backupEditors()
	w.saveDraft()
	if w.disconnect != nil {
		w.disconnect()
	}
	if w.peer != nil {
		w.peer.Close()
		w.peer = nil
	}
	w.parkTools()
	w.git = newGitPanel()
	w.splitShell.Set(terminalPair{})
	w.shells.Set(nil)
	w.activeShell.Set(nil)
	w.termCount = 0
	w.tree.version++
	w.tree.previous = ""
	w.tree.reading++
	w.tree.docs.Set(nil)
	w.tree.file.Set("")
	w.tree.problem.Set("")
	w.tree.info.Set(client.Location{})
	w.tree.preview.Set(nil)
	w.tree.filter.Set("")
	w.tree.entries.Set(nil)
	w.tree.matches.Set(nil)
	w.tree.index.Set(nil)
	w.tree.indexing = false
	w.tree.readPending = false
	clear(w.tree.loading)
	clear(w.tree.loaded)
	clear(w.tree.dirs)
	clear(w.tree.expanded)
	w.processes.reset()
	w.changeExecution = ""
	w.changes.Set(nil)
	w.diffSeq++
	w.diffBusy.Set(false)
	w.diffProblem.Set("")
	w.panel.Set("")
	w.sessions.Set(nil)
	w.selected.Set("")
	w.clearTranscript()
	w.subscription = nil
	w.task.live.Set(nil)
	w.task.agents.Set(nil)
	w.task.afterJoin = nil
	w.input.Set("")
	w.files.Set(nil)
	w.refs.Set(nil)
	w.verifying.Set(false)
	w.selection.draft.Set(nil)
	w.selection.defaults.Set(nil)
	w.selection.models.Set(nil)
	w.selection.permissions.Set(client.Permission{})
	w.receipts.Set(nil)
	w.sending.Set(false)
	w.workspace = nil
	w.target = target{}
	w.remote.Set(false)
	w.isolated.Set("")
	w.credentialWarning.Set("")
	w.dir.Set("")
	w.ready.Set(false)
	w.status.Set("")
	if w.nav.debounce != nil {
		w.nav.debounce.Stop()
		w.nav.debounce = nil
	}
	w.nav.link = turnLink{}
	w.nav.loading.Set(false)
	w.nav.problem.Set("")
	w.nav.query.Set("")
	w.nav.archived.Set(false)
	w.nav.more.Set(false)
	w.scope = ""
	w.watchDirs = nil
	w.draftKey = ""
}

func (w *Window) connect(to target) {
	if w.publishing.Peek() {
		return
	}
	w.leave()
	w.target = to
	if to.includeArchived {
		w.nav.archived.Set(true)
		w.nav.searching.Set(true)
	}
	w.restoreTools()
	w.remote.Set(to.endpoint != "")
	w.dir.Set(to.label())
	w.workspace, w.disconnect = context.WithCancel(w.life)
	w.attach()
}

func (w *Window) attach() {
	if w.disconnect == nil {
		return
	}
	if w.detach != nil {
		w.detach()
	}
	if w.closeLink != nil {
		w.closeLink()
	}
	w.subscription = nil
	w.task.live.Set(nil)
	w.sending.Set(false)
	w.checking.Set(false)
	w.peer = nil
	w.ready.Set(false)
	w.status.Set("Connecting")
	w.notice.Set("")
	ctx, cancel := context.WithCancel(w.workspace)
	w.link, w.closeLink = ctx, cancel
	to, scope, profile := w.target, w.scope, w.profile
	first := w.StartupDial
	w.StartupDial = nil
	go func() {
		var peer *client.Client
		var err error
		for attempt := 0; attempt < 4; attempt++ {
			if attempt > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(250 * time.Millisecond << (attempt - 1)):
				}
			}
			if to.endpoint != "" {
				peer, err = client.DialRemote(ctx, to.endpoint, to.token, w.version)
			} else if attempt == 0 && first != nil && to.dir == w.initial {
				peer, err = first(ctx, w.version)
			} else {
				peer, err = client.DialLocal(ctx, w.bundle.Core, to.dir, w.version)
			}
			if err == nil || errors.Is(err, client.ErrRemoteAuthorization) {
				break
			}
		}
		if err == nil {
			if scope != "" && (scope != to.endpoint+"\x00"+peer.Hello.WorkspaceKey || to.binding != peer.Hello.WorkspaceBinding) {
				err = errors.New(tr("workspace identity changed · reopen the workspace"))
			} else if !slices.Contains(peer.Hello.Capabilities, "session.view") || !slices.Contains(peer.Hello.Capabilities, "turn.lookupSubmission") {
				err = errors.New(tr("runtime lacks session snapshots or submission receipts"))
			}
			if err != nil {
				peer.Close()
			}
		}
		if err != nil {
			w.post(ctx, func() {
				if errors.Is(err, client.ErrRemoteAuthorization) {
					w.status.Set("Authorization required")
					w.target.token = ""
					delete(w.credentials, to.endpoint)
				} else {
					w.status.Set("Disconnected")
				}
				w.notice.Set(tr(err.Error()))
			})
			return
		}
		defer peer.Close()
		var location client.Location
		if err := peer.Call(ctx, "workspace.info", nil, &location); err != nil {
			w.post(ctx, func() { w.status.Set("Disconnected"); w.notice.Set(err.Error()) })
			return
		}
		// Collect the initial local snapshot before posting to the renderer.
		// Selection and draft recovery still belong to the active UI scope.
		var page *sessionPage
		if first != nil && to.endpoint == "" && scope == "" {
			page = readSessions(ctx, peer, "", false, 0)
		}
		journal := client.NewJournal(profile, to.endpoint, peer.Hello.WorkspaceKey)
		pending, journalErr := journal.Pending()
		w.post(ctx, func() {
			w.peer = peer
			if w.StartupTiming != nil {
				w.StartupTiming("workspace")
				w.StartupTiming = nil
			}
			w.scope = to.endpoint + "\x00" + peer.Hello.WorkspaceKey
			w.target.binding = peer.Hello.WorkspaceBinding
			w.tree.info.Set(location)
			if t := w.tools(); scope == "" && t.scope == w.scope {
				w.tree.docs.Set(t.docs)
				t.docs = nil
				w.tree.file.Set(t.file)
				w.tree.filter.Set(t.filter)
				for dir, open := range t.expanded {
					if open {
						w.tree.expanded[dir] = true
					}
				}
			}
			if scope == "" && to.endpoint == "" {
				w.recoverEditors()
			}
			w.restoreFloats()
			w.git.loading = false
			if to.endpoint == "" {
				w.monitorWorkspace(ctx)
				w.loadOrigin()
			}
			w.tree.indexing = false
			w.tree.readPending = false
			clear(w.tree.loading)
			if w.panelVisible("files") {
				w.refreshFiles()
			}
			w.journal = journal
			if len(pending) > 0 {
				w.scanReceipts(pending)
			}
			if scope != "" && w.draftKey != "" {
				w.resumeSelection()
			} else {
				w.listPage(true, 0, page)
			}
			if journalErr != nil {
				w.notice.Set(journalErr.Error())
			}
			w.loadModels()
			if to.endpoint == "" {
				w.loadSpaces(false)
			}
		})
		select {
		case <-ctx.Done():
		case <-peer.Done():
			w.post(ctx, func() {
				w.ready.Set(false)
				w.status.Set("Disconnected")
				if w.detach != nil {
					w.detach()
				}
				w.peer = nil
				w.attach()
			})
		}
	}()
}

func (w *Window) post(ctx context.Context, apply func()) {
	if ctx.Err() != nil {
		return
	}
	w.ui.Post(func() {
		if ctx.Err() == nil {
			apply()
		}
	})
}

// A new draft or disconnected workspace may never get another snapshot.
func (w *Window) clearTranscript() {
	w.view.Set(nil)
	w.rows.Set(nil)
	w.byCall = nil
	w.stream = nil
}

func (w *Window) selectSession(id string) {
	if w.peer == nil {
		return
	}
	w.saveDraft()
	w.dismiss()
	w.studio.trajectory.Set(false)
	w.studio.trace.reset()
	w.verifying.Set(false)
	w.nav.link = turnLink{}
	w.reading.match.Set("")
	w.selected.Set(id)
	w.markRead()
	w.task.agents.Set(nil)
	w.task.started = time.Time{}
	w.remember(id)
	w.notice.Set("")
	w.clearTranscript()
	w.changes.Set(nil)
	w.diffSeq++
	w.diffBusy.Set(false)
	w.diffProblem.Set("")
	w.processes.reset()
	w.changeExecution = ""
	w.tree.matches.Set(nil)
	w.restoreDraft()
	w.resumeSelection()
}

func (w *Window) resumeSelection() {
	if w.detach != nil {
		w.detach()
	}
	w.studio.trace.loading = false
	ctx, cancel := context.WithCancel(w.link)
	w.session, w.detach = ctx, cancel
	w.verifying.Set(false)
	w.task.live.Set(nil)
	w.task.busy.Set(false)
	w.task.afterJoin = nil
	w.task.status.Set("")
	id := w.selected.Peek()
	w.subscription = nil
	if id == "" {
		w.selection.defaults.Set(nil)
		w.previewSettings(w.selection.draft.Peek(), false)
		w.ready.Set(true)
		w.status.Set("Connected")
		return
	}
	w.ready.Set(false)
	w.status.Set("Syncing")
	w.subscription = w.peer.Watch(ctx, id, w.view.Peek(), func(u client.Update) {
		// One UI delivery in flight bounds memory even when the window is busy.
		ack := make(chan struct{})
		w.post(ctx, func() { defer close(ack); w.receive(u) })
		select {
		case <-ack:
		case <-ctx.Done():
		}
	})
}

func (w *Window) receive(u client.Update) {
	if v := u.View; v != nil {
		w.install(v)
		w.view.Set(v)
		w.revealTurn()
		if u.State == "occupied" {
			w.studio.trace.reset()
			w.task.live.Set(nil)
			w.task.afterJoin = nil
			w.ready.Set(false)
			w.status.Set("In use")
			return
		}
		w.refreshTrace()
		w.reconcilePending()
		if w.panelVisible("changes") {
			w.loadChanges()
		}
	}
	for _, e := range u.Events {
		w.observe(e)
		switch e.Kind {
		case "task_started", "task_finished", "task_discarded", "approval_required", "external_wait_required", "model_recovery_required":
			if w.desktop.window != nil {
				w.updateTasks(false)
			}
		}
		switch e.Kind {
		case "config_reloaded":
			w.loadModels()
			if w.selected.Peek() == "" {
				w.previewSettings(w.selection.draft.Peek(), false)
			}
			w.subscription.Refresh()
		case "model_stream":
			w.delta(e)
		case "task_finished", "task_discarded":
			w.list(false)
			w.subscription.Refresh()
		case "extension":
			w.loadInteractions()
			w.subscription.Refresh()
		case "command_started", "command_finished":
			if w.panelVisible("commands") {
				w.loadCommands()
			}
		default:
			w.subscription.Refresh()
		}
	}
	switch u.State {
	case "syncing":
		w.ready.Set(false)
		w.status.Set("Syncing")
	case "ready":
		if w.panelVisible("commands") {
			w.loadCommands()
		}
		w.loadInteractions()
		w.ready.Set(true)
		w.status.Set("Connected")
		w.refreshTrace()
		if run := w.task.afterJoin; run != nil {
			w.task.afterJoin = nil
			run()
		}
	case "lost":
		w.task.live.Set(nil)
		w.ready.Set(false)
		w.status.Set("Disconnected")
		w.notice.Set(tr("Live updates interrupted · reconnect before sending or approving"))
	}
}
