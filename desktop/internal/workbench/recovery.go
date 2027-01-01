package workbench

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	review "github.com/afterlune/lune/app/extensions/workspacereview"
	"github.com/afterlune/lune/desktop/internal/client"
	"github.com/afterlune/lune/desktop/internal/platform"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
)

type storedDraft struct {
	Key, Text, Submission, Mode string
	Plan                        bool
	Files                       []attachment
	Refs                        []reference
}
type unsavedFile struct {
	Name, Text, Version, Original string
	BOM                           bool
}
type draftBackup struct {
	data    storedDraft
	present bool
	target  *backupTarget
}
type editorBackup struct{ files map[string]*fileBackup }
type fileBackup struct {
	target  *backupTarget
	doc     *document
	version uint64
	base    string
}
type alternate struct {
	ID, Key string
	At      time.Time
	Draft   *storedDraft
	File    *unsavedFile
}

// Only the writer touches a target's revision and alternate ID. Snapshot
// capture happens on the UI thread, serialization and publication do not.
type backupTarget struct {
	bucket, key, scope, alternate string
	rev                           int64
}
type backupJob struct {
	target  *backupTarget
	capture func() (any, error)
}
type recoveryWriter struct {
	mu          sync.Mutex
	pending     []backupJob
	active      bool
	done        sync.WaitGroup
	failures    map[*backupTarget]backupJob
	cancel      func()
	firstChange time.Time
}

func collection(kind, scope string) string {
	return fmt.Sprintf("%s-%x", kind, sha256.Sum256([]byte(scope)))
}

func (w *Window) usePrivate(p *platform.PrivateStore) {
	w.private = p
	w.recoveries = map[string]*draftBackup{}
	w.editors = map[string]*editorBackup{}
	w.writer.failures = map[*backupTarget]backupJob{}
}
func (w *Window) recoveryError(err error) {
	if errors.Is(err, platform.ErrStale) {
		w.notice.Set(tr("A second recovery copy was saved · review both versions"))
		return
	}
	w.notice.Set(tr("Cannot save or read private recovery data"))
}

func (w *Window) queueBackup(job backupJob) {
	q := &w.writer
	q.mu.Lock()
	defer q.mu.Unlock()
	// Keep barriers (review and explicit removal) ordered. A replacement
	// must stay after its prerequisites, notably the first session backup.
	for i := len(q.pending) - 1; i >= 0 && job.target != nil; i-- {
		if q.pending[i].target == nil {
			break
		}
		if q.pending[i].target == job.target {
			q.pending = slices.Delete(q.pending, i, i+1)
			break
		}
	}
	q.pending = append(q.pending, job)
	if !q.active {
		q.active = true
		q.done.Add(1)
		go w.writeBackups()
	}
}

// afterBackup runs on the single writer after the snapshot for target.
// The caller may start work or release a receipt only on success.
func (w *Window) afterBackup(target *backupTarget, done func(bool)) {
	w.queueBackup(backupJob{capture: func() (any, error) {
		_, failed := w.writer.failures[target]
		done(!failed)
		return nil, nil
	}})
}
func (w *Window) writeBackups() {
	q := &w.writer
	defer q.done.Done()
	for {
		q.mu.Lock()
		if len(q.pending) == 0 {
			q.active = false
			q.mu.Unlock()
			return
		}
		job := q.pending[0]
		q.pending[0] = backupJob{}
		q.pending = q.pending[1:]
		q.mu.Unlock()
		value, err := job.capture()
		if job.target == nil {
			continue
		}
		conflict := false
		if err == nil {
			conflict, err = w.publishBackup(job.target, value)
		}
		q.mu.Lock()
		if err != nil {
			q.failures[job.target] = job
		} else {
			delete(q.failures, job.target)
		}
		q.mu.Unlock()
		if (err != nil || conflict) && w.ui != nil {
			if err == nil {
				err = platform.ErrStale
			}
			w.post(w.life, func() { w.recoveryError(err) })
		}
	}
}
func (w *Window) publishBackup(t *backupTarget, value any) (bool, error) {
	conflict := false
	if t.alternate == "" {
		rev, err := w.private.Put(t.bucket, t.key, t.rev, value)
		if err == nil {
			t.rev = rev
			return false, nil
		}
		if !errors.Is(err, platform.ErrStale) {
			return false, err
		}
		// A stale delete is acknowledgement of our own previous version only.
		// Leave the other window's record alone, including on subsequent edits.
		t.rev = 0
		if value == nil {
			return false, nil
		}
		conflict = true
		t.alternate = client.ID()
	}
	bucket := collection("conflicts", t.scope)
	var stored any
	if value != nil {
		a := alternate{ID: t.alternate, Key: t.key, At: time.Now()}
		switch v := value.(type) {
		case storedDraft:
			a.Draft = &v
		case unsavedFile:
			a.File = &v
		default:
			return false, platform.ErrVault
		}
		stored = a
	}
	rev, err := w.private.Put(bucket, t.alternate, t.rev, stored)
	if errors.Is(err, platform.ErrStale) {
		if stored != nil {
			t.alternate = client.ID()
			a := stored.(alternate)
			a.ID = t.alternate
			rev, err = w.private.Put(bucket, t.alternate, 0, a)
			conflict = true
		} else {
			rev, err = 0, nil
		}
	}
	if err == nil {
		t.rev = rev
		if stored == nil {
			t.alternate = ""
		}
	}
	return conflict, err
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
	scope := key
	if i := strings.LastIndexByte(key, 0); i >= 0 {
		scope = key[:i]
	}
	r.target = &backupTarget{bucket: "draft", key: key, scope: scope, rev: rev}
	r.present = rev != 0
	w.recoveries[key] = r
	return r
}
func (w *Window) backupDraft(ticket *submission) bool {
	if w.private == nil || w.draftKey == "" {
		return false
	}
	key := w.draftKey
	r := w.loadDraftBackup(key)
	if r.target == nil {
		return false
	}
	d := storedDraft{Key: key, Text: w.input.Peek(), Plan: w.task.plan.Peek(), Files: w.files.Peek(), Refs: w.refs.Peek()}
	if ticket != nil {
		d.Submission = ticket.ref.ID
		d.Mode, _ = ticket.params["mode"].(string)
	}
	if ticket == nil && r.data.Text == d.Text && r.data.Plan == d.Plan && sameFiles(r.data.Files, d.Files) && sameReferences(r.data.Refs, d.Refs) {
		return true
	}
	if d.Text == "" && !d.Plan && len(d.Files) == 0 && len(d.Refs) == 0 {
		w.forgetDraft(key, "")
		return true
	}
	r.present, r.data = true, d
	w.queueBackup(backupJob{r.target, func() (any, error) { return d, nil }})
	return true
}
func (w *Window) forgetDraft(key, submission string) {
	if w.private == nil || key == "" {
		return
	}
	r := w.loadDraftBackup(key)
	if !r.present || submission != "" && r.data.Submission != submission {
		return
	}
	if submission != "" && w.draftKey == key && w.input.Peek() == r.data.Text && sameFiles(w.files.Peek(), r.data.Files) && sameReferences(w.refs.Peek(), r.data.Refs) {
		w.input.Set("")
		w.files.Set(nil)
		w.refs.Set(nil)
	}
	r.present = false
	r.data = storedDraft{}
	w.queueBackup(backupJob{r.target, emptyBackup})
}
func emptyBackup() (any, error) { return nil, nil }

func (w *Window) persistEditors(scope string, docs []*document) {
	if scope == "" || w.private == nil {
		return
	}
	backup := w.editors[scope]
	if backup == nil {
		return
	}
	dirty := map[string]bool{}
	for _, d := range docs {
		if d.local == nil || d.discarding || !d.state.Buffer.Modified() {
			continue
		}
		dirty[d.name] = true
		current := backup.files[d.name]
		if current == nil {
			current = &fileBackup{target: &backupTarget{bucket: collection("editor", scope), scope: scope, key: d.name}}
			backup.files[d.name] = current
		}
		version := d.state.Buffer.Version()
		if current.doc == d && current.version == version && current.base == d.saved.Version {
			continue
		}
		snapshot := d.state.Buffer.Snapshot()
		saved := unsavedFile{Name: d.name, Original: d.saved.Text, Version: d.saved.Version, BOM: d.saved.BOM}
		current.doc, current.version, current.base = d, version, d.saved.Version
		w.queueBackup(backupJob{current.target, func() (any, error) {
			var buf bytes.Buffer
			if _, err := snapshot.WriteTo(&buf); err != nil {
				return nil, err
			}
			saved.Text = buf.String()
			return saved, nil
		}})
	}
	for name, file := range backup.files {
		if !dirty[name] && file.doc != nil {
			file.doc = nil
			w.queueBackup(backupJob{file.target, emptyBackup})
		}
	}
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
	bucket := collection("editor", scope)
	rows, err := platform.Records[unsavedFile](w.private, bucket)
	if err != nil {
		w.recoveryError(err)
		return
	}
	backup := &editorBackup{files: map[string]*fileBackup{}}
	w.editors[scope] = backup
	if len(rows) == 0 {
		return
	}
	for _, row := range rows {
		r := row.Value
		if w.tree.document(r.Name) != nil {
			continue
		}
		d := w.restoreBuffer(r)
		backup.files[r.Name] = &fileBackup{target: &backupTarget{bucket: bucket, key: r.Name, scope: scope, rev: row.Revision}, doc: d, version: d.state.Buffer.Version(), base: d.saved.Version}
	}
	w.activateTab("files")
	w.notice.Set(tr("Recovered unsaved edits · review before saving"))
}
func (w *Window) restoreBuffer(r unsavedFile) *document {
	d := w.newDocument(r.Name, w.peer.Workspace(), review.Document{Text: r.Original, Version: r.Version, BOM: r.BOM})
	d.state.Buffer.EditWithLineEndings(editor.Edit{Start: 0, End: d.state.Buffer.Len(), Text: r.Text})
	d.changed.Set(true)
	w.tree.docs.Set(append(slices.Clone(w.tree.docs.Peek()), d))
	w.tree.show(d)
	return d
}

func (w *Window) flushRecovery() bool {
	if w.private == nil {
		return true
	}
	q := &w.writer
	if q.cancel != nil {
		q.cancel()
		q.cancel = nil
		q.firstChange = time.Time{}
	}
	ok := w.draftKey == "" || w.backupDraft(nil)
	w.backupEditors()
	q.done.Wait()
	for _, job := range maps.Clone(q.failures) {
		w.queueBackup(job)
	}
	q.done.Wait()
	return ok && len(q.failures) == 0
}
func (w *Window) startRecovery() {
	if w.private == nil {
		return
	}
	ui.Effect(func() {
		_ = w.input.Get()
		_ = w.files.Get()
		_ = w.refs.Get()
		_ = w.task.plan.Get()
		w.recoveryChanged()
	})
}
func (w *Window) recoveryChanged() {
	if w.private == nil || w.ui == nil || w.life.Err() != nil {
		return
	}
	// Continuous typing must still reach durable storage.
	q := &w.writer
	if q.cancel != nil {
		q.cancel()
	} else {
		q.firstChange = time.Now()
	}
	delay := min(350*time.Millisecond, max(0, 2*time.Second-time.Since(q.firstChange)))
	q.cancel = w.ui.After(delay, func() {
		w.writer.cancel = nil
		if w.life.Err() == nil {
			w.backupDraft(nil)
			w.backupEditors()
		}
	})
}
func sameReferences(a, b []reference) bool {
	return slices.EqualFunc(a, b, func(x, y reference) bool { x.Stale = false; y.Stale = false; return x == y })
}
