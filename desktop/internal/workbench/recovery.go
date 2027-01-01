package workbench

import (
	"bytes"
	"errors"
	review "github.com/afterlune/lune/app/extensions/workspacereview"
	"slices"
	"time"

	"github.com/afterlune/lune/desktop/internal/platform"
	"github.com/egoist/mygo/ui/editor"
)

type storedDraft struct {
	Text, Submission string
	Plan             bool
	Files            []attachment
	Refs             []reference
}
type draftBackup struct {
	rev  int64
	data storedDraft
}
type unsavedFile struct {
	Name, Text, Version, Original string
	BOM                           bool
}
type editorBackup struct {
	rev      int64
	versions map[*document]uint64
}

func (w *Window) usePrivate(p *platform.PrivateStore) {
	w.private = p
	w.recoveries = map[string]*draftBackup{}
	w.editors = map[string]*editorBackup{}
}
func (w *Window) recoveryError(err error) {
	if errors.Is(err, platform.ErrStale) {
		w.notice.Set(tr("Recovery copy updated in another window · local edits kept in memory"))
		return
	}
	w.notice.Set(tr("Cannot save or read private recovery data"))
}
func (w *Window) loadDraftBackup(key string) *draftBackup {
	if r := w.recoveries[key]; r != nil {
		return r
	}
	r := new(draftBackup)
	rev, err := w.private.Get("draft", key, &r.data)
	if err != nil {
		w.recoveryError(err)
		return r
	}
	r.rev = rev
	w.recoveries[key] = r
	return r
}
func (w *Window) backupDraft(submission string) bool {
	if w.private == nil || w.draftKey == "" {
		return false
	}
	key := w.draftKey
	r := w.loadDraftBackup(key)
	d := storedDraft{w.input.Peek(), submission, w.task.plan.Peek(), w.files.Peek(), w.refs.Peek()}
	if submission == "" && r.data.Text == d.Text && r.data.Plan == d.Plan && sameFiles(r.data.Files, d.Files) && sameReferences(r.data.Refs, d.Refs) {
		return true
	}
	if d.Text == "" && !d.Plan && len(d.Files) == 0 && len(d.Refs) == 0 {
		w.forgetDraft(key, "")
		return true
	}
	rev, err := w.private.Put("draft", key, r.rev, d)
	if err != nil {
		w.recoveryError(err)
		return false
	}
	r.rev, r.data = rev, d
	return true
}
func (w *Window) forgetDraft(key, submission string) {
	if w.private == nil || key == "" {
		return
	}
	r := w.loadDraftBackup(key)
	if r.rev == 0 || submission != "" && r.data.Submission != submission {
		return
	}
	if _, err := w.private.Put("draft", key, r.rev, nil); err != nil {
		w.recoveryError(err)
		return
	}
	if submission != "" && w.draftKey == key && w.input.Peek() == r.data.Text && sameFiles(w.files.Peek(), r.data.Files) && sameReferences(w.refs.Peek(), r.data.Refs) {
		w.input.Set("")
		w.files.Set(nil)
		w.refs.Set(nil)
	}
	delete(w.recoveries, key)
}

func (w *Window) persistEditors(scope string, docs []*document) {
	if scope == "" || w.private == nil {
		return
	}
	backup := w.editors[scope]
	if backup == nil {
		return
	}
	versions := map[*document]uint64{}
	for _, d := range docs {
		if d.local != nil && !d.discarding && d.state.Buffer.Modified() {
			versions[d] = d.state.Buffer.Version()
		}
	}
	if len(versions) == len(backup.versions) {
		same := true
		for d, v := range versions {
			if prev, ok := backup.versions[d]; !ok || prev != v {
				same = false
				break
			}
		}
		if same {
			return
		}
	}
	var records []unsavedFile
	for d := range versions {
		var buf bytes.Buffer
		if _, err := d.state.Buffer.WriteTo(&buf); err != nil {
			w.recoveryError(err)
			return
		}
		records = append(records, unsavedFile{d.name, buf.String(), d.saved.Version, d.saved.Text, d.saved.BOM})
	}
	var payload any
	if len(records) > 0 {
		payload = records
	}
	rev, err := w.private.Put("buffers", scope, backup.rev, payload)
	if err != nil {
		w.recoveryError(err)
		return
	}
	backup.rev, backup.versions = rev, versions
}
func (w *Window) backupEditors() {
	if w.private == nil {
		return
	}
	w.persistEditors(w.scope, w.tree.docs.Peek())
	for _, space := range w.studio.spaces {
		if space.scope != w.scope {
			w.persistEditors(space.scope, space.docs)
		}
	}
}
func (w *Window) recoverEditors() {
	if w.private == nil || w.scope == "" || w.editors[w.scope] != nil || w.peer.Workspace() == nil {
		return
	}
	scope := w.scope
	var rows []unsavedFile
	rev, err := w.private.Get("buffers", scope, &rows)
	if err != nil {
		w.recoveryError(err)
		return
	}
	backup := &editorBackup{rev: rev, versions: map[*document]uint64{}}
	w.editors[scope] = backup
	if len(rows) == 0 {
		return
	}
	// Restore locally first. checkDocument compares the current disk version
	// without ever acknowledging somebody else's changes as our baseline.
	for _, r := range rows {
		if w.tree.document(r.Name) != nil {
			continue
		}
		d := newDocument(r.Name, w.peer.Workspace(), review.Document{Text: r.Original, Version: r.Version, BOM: r.BOM})
		d.state.Buffer.EditWithLineEndings(editor.Edit{Start: 0, End: d.state.Buffer.Len(), Text: r.Text})
		d.changed.Set(true)
		w.tree.docs.Set(append(slices.Clone(w.tree.docs.Peek()), d))
		w.tree.show(d)
		backup.versions[d] = d.state.Buffer.Version()
	}
	w.activateTab("files")
	w.notice.Set(tr("Recovered unsaved edits · review before saving"))
}

func (w *Window) flushRecovery() { w.backupDraft(""); w.backupEditors() }
func (w *Window) recoveryTick() {
	if w.life.Err() != nil || w.private == nil {
		return
	}
	w.flushRecovery()
	w.ui.After(900*time.Millisecond, w.recoveryTick)
}

func sameReferences(a, b []reference) bool {
	return slices.EqualFunc(a, b, func(x, y reference) bool { x.Stale = false; y.Stale = false; return x == y })
}
