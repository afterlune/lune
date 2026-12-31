package workbench

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/afterlune/lune/native/internal/client"
	"github.com/egoist/mygo/ui"
)

func (w *Window) sessionMenu(m *ui.Menu, item client.Session) {
	id := item.ID
	active := id == w.selected.Peek()
	disabled := w.peer == nil || active && !w.ready.Peek()
	busy := disabled || active && w.busy()
	m.Item("Rename…").Disabled(disabled).OnClick(func() { w.rename(item) })
	if item.RequiresRebind {
		m.Item("Rebind…").Disabled(disabled).OnClick(func() {
			w.confirm("Rebind session", "Use this workspace for future turns in “"+sessionTitle(item)+"”?", "Rebind", func() { w.manage(id, "session.rebind", nil) })
		})
	}
	m.Item("Export Markdown…").Disabled(disabled).OnClick(func() { w.export(id) })
	m.Item("Fork session").Disabled(busy).OnClick(func() { w.fork(id) })
	if active {
		m.Item("Activity").OnClick(func() { w.agents("") })
		m.Item("Compact context").Disabled(busy).OnClick(w.compact)
		m.Item("Rewind…").Disabled(busy).OnClick(w.rewind)
	}
	m.Separator()
	action := "Archive"
	if item.Archived {
		action = "Restore"
	}
	m.Item(action).Disabled(disabled).OnClick(func() { w.manage(id, "session.setArchived", client.Params{"archived": !item.Archived}) })
	m.Item("Delete…").Danger().Disabled(busy).OnClick(func() {
		w.confirm("Delete session", "Permanently delete “"+sessionTitle(item)+"” and its history? Files stay unchanged.", "Delete", func() { w.manage(id, "session.delete", nil) })
	})
}

func (w *Window) rename(item client.Session) {
	w.prompt("Rename session", "", item.Title, "Rename", func(title string) { w.manage(item.ID, "session.setTitle", client.Params{"title": title}) })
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
	w.notice.Set("Compacting context…")
	request(w, w.session, func(ctx context.Context, c *client.Client) (compactResult, error) {
		var result compactResult
		err := c.Call(ctx, "session.compact", client.Params{"sessionId": id}, &result)
		return result, err
	}, func(v compactResult) {
		if v.Compacted {
			w.notice.Set(fmt.Sprintf("Compacted · %d → %d · %s", v.Before, v.After, v.Backend))
		} else {
			w.notice.Set("No compaction needed")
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
	w.prompt("Rewind session", "How many recent user turns should be removed? Files stay unchanged.", "1", "Preview", func(text string) {
		turns, err := strconv.Atoi(text)
		if err != nil || turns <= 0 {
			w.notice.Set("Enter a positive number of turns")
			return
		}
		w.preview(turns, func(result preview) {
			desc := fmt.Sprintf("Remove %d turns? Files stay unchanged.\n\n%s", result.Removed, strings.Join(result.Excerpts, "\n"))
			w.confirm("Rewind session", desc, "Rewind", func() {
				w.manage(w.selected.Peek(), "session.rewind", client.Params{"turns": turns, "digest": result.Digest})
			})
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
