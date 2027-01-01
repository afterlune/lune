package workbench

import (
	"errors"
	"slices"
	"strings"

	"github.com/afterlune/lune/desktop/internal/platform"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
)

func recoveredRefs(refs []reference) []reference {
	refs = slices.Clone(refs)
	for i := range refs {
		if refs[i].Path != "" {
			refs[i].Stale = true
		}
	}
	return refs
}

type recoveryItem struct {
	alternate
	bucket   string
	revision int64
}

func recoveryItems(db *platform.PrivateStore, scope string) ([]recoveryItem, error) {
	conflicts := collection("conflicts", scope)
	copies, err := platform.Records[alternate](db, conflicts)
	if err != nil {
		return nil, err
	}
	var items []recoveryItem
	for _, r := range copies {
		items = append(items, recoveryItem{r.Value, conflicts, r.Revision})
	}
	bucket := collection("editor", scope)
	files, err := platform.Records[unsavedFile](db, bucket)
	if err != nil {
		return nil, err
	}
	for _, r := range files {
		items = append(items, recoveryItem{alternate{ID: r.Value.Name, Key: r.Value.Name, File: &r.Value}, bucket, r.Revision})
	}
	drafts, err := platform.Records[storedDraft](db, "draft")
	if err != nil {
		return nil, err
	}
	for _, r := range drafts {
		if strings.HasPrefix(r.Value.Key, scope+"\x00") {
			items = append(items, recoveryItem{alternate{ID: r.Value.Key, Key: r.Value.Key, Draft: &r.Value}, "draft", r.Revision})
		}
	}
	slices.SortStableFunc(items, func(a, b recoveryItem) int {
		if a.Key == b.Key {
			return b.At.Compare(a.At)
		}
		return strings.Compare(a.Key, b.Key)
	})
	return items, nil
}

// Serialize explicit reads and removals behind pending snapshots.
func (w *Window) recoveryCenter() {
	if w.private == nil {
		w.notice.Set(tr("Secure storage unavailable · drafts and automations disabled"))
		return
	}
	if w.scope == "" || w.link == nil {
		w.notice.Set(tr("Open workspace"))
		return
	}
	w.backupDraft(nil)
	w.backupEditors()
	scope, ctx := w.scope, w.link
	w.show(tr("Recovery center"), 710, func() { ui.Text(tr("Loading…")).Style(muted) })
	pending := w.dialog.Peek()
	w.queueBackup(backupJob{capture: func() (any, error) {
		items, err := recoveryItems(w.private, scope)
		w.post(ctx, func() {
			if w.dialog.Peek() != pending {
				return
			}
			if err != nil {
				w.dismiss()
				w.recoveryError(err)
				return
			}
			w.show(tr("Recovery center"), 710, func() { w.recoveryList(items) })
		})
		return nil, nil
	}})
}
func (w *Window) recoveryList(items []recoveryItem) {
	if len(items) == 0 {
		ui.Text(tr("No saved drafts or edits in this workspace")).Style(muted)
		return
	}
	ui.List(items, func(r recoveryItem) string { return r.bucket + "\x00" + r.ID }, func(item recoveryItem, _ ui.ListRow) {
		ui.Row().Style(s.Grow(1), s.MinWidth(0), s.Align(s.Center), s.Gap(8), s.Padding(6)).Children(func() {
			ui.Text(item.label()).Style(s.Grow(1), ellipsis).TooltipTruncated()
			ui.Button(tr("Review")).OnClick(func() { w.reviewRecovery(item) })
			iconButton(tr("Delete"), closeIcon, func() {
				w.confirm(tr("Delete recovery copy?"), item.label(), tr("Delete"), func() { w.deleteRecovery(item) })
			})
		})
	}).Style(s.Height(func() float32 { return min(430, max(120, w.size.Get().Height-235), float32(len(items)*54)) }))
}
func (w *Window) deleteRecovery(item recoveryItem) {
	ctx := w.link
	w.queueBackup(backupJob{capture: func() (any, error) {
		_, err := w.private.Put(item.bucket, item.ID, item.revision, nil)
		w.post(ctx, func() {
			if err != nil {
				if errors.Is(err, platform.ErrStale) {
					w.notice.Set(tr(err.Error()))
				} else {
					w.recoveryError(err)
				}
				return
			}
			if item.bucket == "draft" && item.Key != w.draftKey {
				delete(w.drafts, item.Key)
				delete(w.recoveries, item.Key)
			}
			if w.dialog.Peek() == nil {
				w.recoveryCenter()
			}
		})
		return nil, nil
	}})
}
func (r recoveryItem) label() string {
	name := r.Key
	if r.Draft != nil {
		name = tr("Draft") + " · " + strings.TrimSpace(r.Draft.Text)
		if i := strings.LastIndexByte(r.Key, 0); i >= 0 {
			name = r.Key[i+1:] + " " + name
		}
	}
	if !r.At.IsZero() {
		name = tr("Conflict") + " · " + r.At.Local().Format(dateLayout) + " · " + name
	}
	return name
}

func (w *Window) reviewRecovery(r recoveryItem) {
	if r.Draft != nil {
		w.show(tr("Draft"), 720, func() {
			ui.ScrollView().Style(s.MaxHeight(310)).Children(func() {
				ui.Text(r.Draft.Text).Selectable()
				for _, ref := range r.Draft.Refs {
					ui.Text(ref.Title).Style(muted, ellipsis)
				}
				for _, file := range r.Draft.Files {
					ui.Text(file.Name).Style(muted, ellipsis)
				}
			})
			ui.PrimaryButton(tr("Restore in new session")).OnClick(func() { w.createFromSelection(nil, *r.Draft) })
		})
		return
	}
	file := r.File
	if file == nil || w.peer.Workspace() == nil {
		return
	}
	before := readOnlyEditor(file.Name, file.Original).Buffer
	if d := w.tree.document(file.Name); d != nil {
		before = d.state.Buffer
	}
	diff := &editor.DiffState{Old: before, New: readOnlyEditor(file.Name, file.Text).Buffer}
	w.show(file.Name, 920, func() {
		ui.Text(tr("Current or original on the left · recovery copy on the right")).Style(muted)
		editor.DiffView(diff).Style(s.Height(320))
		ui.PrimaryButton(tr("Restore unsaved edits")).OnClick(func() {
			if d := w.tree.document(file.Name); d != nil {
				if d.busy.Peek() || d.state.Buffer.Modified() {
					w.task.errorText.Set(tr("Save or close the open file first"))
					return
				}
				w.closeDocs([]*document{d})
			}
			w.dismiss()
			w.restoreBuffer(*file)
			w.activateTab("files")
		})
	})
}
