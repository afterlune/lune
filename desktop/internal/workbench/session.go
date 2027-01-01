package workbench

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/afterlune/lune/desktop/internal/client"
	"github.com/egoist/mygo/ui"
)

func (w *Window) sessionMenu(m *ui.Menu, item client.Session) {
	id := item.ID
	active := id == w.selected.Peek()
	disabled := w.peer == nil || active && !w.ready.Peek()
	busy := disabled || active && w.busy()
	m.Item(tr("Rename…")).Disabled(disabled).OnClick(func() { w.rename(item) })
	if item.RequiresRebind {
		m.Item(tr("Rebind…")).Disabled(disabled).OnClick(func() {
			w.confirm(tr("Rebind session"), tr("Use this workspace for future turns in “")+sessionTitle(item)+tr("”?"), tr("Rebind"), func() { w.manage(id, "session.rebind", nil) })
		})
	}
	m.Item(tr("Export Markdown…")).Disabled(disabled).OnClick(func() { w.export(id) })
	m.Item(tr("Fork session")).Disabled(busy).OnClick(func() { w.fork(id) })
	if active {
		m.Item(tr("Activity")).OnClick(func() { w.agents("") })
		m.Item(tr("Compact context")).Disabled(busy).OnClick(w.compact)
		m.Item(tr("Rewind…")).Disabled(busy).OnClick(w.rewind)
	}
	m.Separator()
	action := tr("Archive")
	if item.Archived {
		action = tr("Restore")
	}
	m.Item(action).Disabled(disabled).OnClick(func() { w.manage(id, "session.setArchived", client.Params{"archived": !item.Archived}) })
	m.Item(tr("Delete…")).Danger().Disabled(busy).OnClick(func() {
		w.deleteSession(item)
	})
}
func (w *Window) deleteSession(item client.Session) {
	id := item.ID
	w.confirm(tr("Delete session"), tr("Permanently delete “")+sessionTitle(item)+tr("” and its history? Files stay unchanged."), tr("Delete"), func() { w.manage(id, "session.delete", nil) })
}

func (w *Window) rename(item client.Session) {
	w.prompt(tr("Rename session"), "", item.Title, tr("Rename"), func(title string) { w.manage(item.ID, "session.setTitle", client.Params{"title": title}) })
}

func (w *Window) manage(id, method string, p client.Params) {
	if p == nil {
		p = client.Params{}
	}
	p["sessionId"] = id
	request(w, w.link, func(ctx context.Context, c *client.Client) (bool, error) {
		return true, c.Call(ctx, method, p, nil)
	}, func(bool) {
		if id == w.selected.Peek() {
			switch {
			case method == "session.delete" || method == "session.setArchived" && p["archived"] == true:
				w.selectSession("")
			case method == "session.rebind":
				w.resumeSelection()
			default:
				w.subscription.Refresh()
			}
		}
		if method == "session.delete" {
			delete(w.drafts, w.scope+"\x00"+id)
			w.forgetDraft(w.scope+"\x00"+id, "")
		}
		w.list(false)
	})
}

func (w *Window) fork(id string) {
	request(w, w.link, func(ctx context.Context, c *client.Client) (client.Session, error) {
		var result client.Session
		err := c.Call(ctx, "session.fork", client.Params{"sessionId": id}, &result)
		return result, err
	}, func(v client.Session) { w.list(false); w.selectSession(v.ID) })
}

type compactResult struct {
	Compacted         bool
	Backend, Fallback string
	Before            int `json:"before_tokens"`
	After             int `json:"after_tokens"`
}

func (w *Window) compact() {
	id := w.selected.Peek()
	if id == "" || w.busy() || !w.ready.Peek() {
		return
	}
	w.notice.Set(tr("Compacting context…"))
	request(w, w.session, func(ctx context.Context, c *client.Client) (compactResult, error) {
		var result compactResult
		err := c.Call(ctx, "session.compact", client.Params{"sessionId": id}, &result)
		return result, err
	}, func(v compactResult) {
		if v.Compacted {
			w.notice.Set(fmt.Sprintf(tr("Compacted · %d → %d · %s"), v.Before, v.After, v.Backend))
		} else {
			w.notice.Set(tr("No compaction needed"))
		}
		w.subscription.Refresh()
	})
}

type preview struct {
	Digest   string
	Removed  int
	Excerpts []string
}

func (w *Window) rewind() {
	w.prompt(tr("Rewind session"), tr("How many recent user turns should be removed? Files stay unchanged."), "1", tr("Preview"), w.previewRewind)
}
func (w *Window) previewRewind(text string) {
	turns, err := strconv.Atoi(text)
	if err != nil || turns <= 0 {
		w.notice.Set(tr("Enter a positive number of turns"))
		return
	}
	w.preview(turns, func(result preview) {
		desc := fmt.Sprintf(tr("Remove %d turns? Files stay unchanged.\n\n%s"), result.Removed, strings.Join(result.Excerpts, "\n"))
		w.confirm(tr("Rewind session"), desc, tr("Rewind"), func() {
			w.manage(w.selected.Peek(), "session.rewind", client.Params{"turns": turns, "digest": result.Digest})
		})
	})
}

func (w *Window) preview(turns int, apply func(preview)) {
	id := w.selected.Peek()
	if id == "" || !w.ready.Peek() || w.busy() {
		return
	}
	request(w, w.session, func(ctx context.Context, c *client.Client) (preview, error) {
		var result preview
		err := c.Call(ctx, "session.rewindPreview", client.Params{"sessionId": id, "turns": turns}, &result)
		return result, err
	}, apply)
}
