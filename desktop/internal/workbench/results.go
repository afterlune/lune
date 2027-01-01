package workbench

import (
	"context"
	"fmt"
	"github.com/afterlune/lune/app/extensions/workspacereview"
	"github.com/afterlune/lune/desktop/internal/client"
	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
)

var replyLinks = regexp.MustCompile(`\[[^\]\n]*\]\((?:<([^>\n]+)>|([^()\n]+))\)`)

func linkedFiles(ctx context.Context, ws *workspacereview.Workspace, text string) []workspacereview.Delivery {
	if ws == nil {
		return nil
	}
	var found []workspacereview.Delivery
	for _, parts := range replyLinks.FindAllStringSubmatch(text, 32) {
		if ctx.Err() != nil {
			return nil
		}
		link, _, _ := strings.Cut(parts[1]+parts[2], "#")
		d, err := ws.Delivery(link)
		if err == nil && !slices.Contains(found, d) {
			found = append(found, d)
		}
	}
	return found
}

// Only an explicit link click may open a local delivery. Use the same
// workspace checks as result cards and keep remote paths off the local disk.
func (w *Window) documentLink(source, link string) bool {
	if strings.HasPrefix(link, "#") {
		return false
	}
	u, err := url.Parse(link)
	if err != nil {
		return true
	}
	if u.IsAbs() {
		return u.Scheme != "https" && u.Scheme != "http" && u.Scheme != "mailto"
	}
	ws := w.peer.Workspace()
	if ws == nil || u.Host != "" || u.Path == "" {
		return true
	}
	name := u.Path
	if source != "" && !path.IsAbs(name) {
		name = path.Join(path.Dir(source), name)
	}
	delivery, err := ws.Delivery(url.PathEscape(name))
	if err != nil {
		w.notice.Set(tr("Linked file unavailable in this workspace"))
		return true
	}
	w.openDelivery(delivery)
	return true
}
func (w *Window) openDelivery(d workspacereview.Delivery) {
	ws := w.peer.Workspace()
	if ws == nil {
		return
	}
	ext := strings.ToLower(path.Ext(d.Path))
	switch ext {
	case ".jpg", ".jpeg", ".png":
		data, err := ws.DeliveryImage(d)
		if err != nil {
			w.notice.Set(err.Error())
			return
		}
		w.previewAttachment(attachment{Name: path.Base(d.Path), MediaType: mediaTypes[ext], Data: data})
	default:
		w.openPanel("files")
		w.previewFile(d.Path)
	}
}
func (w *Window) resultCard(m *message) {
	if w.session == nil || w.peer == nil || m.text == nil {
		return
	}
	ctx, cancel := context.WithCancel(w.session)
	ui.OnCleanup(cancel)
	c, id, text := w.peer, w.selected.Peek(), m.text.Peek()
	changes := ui.NewSignal[*client.Changes](nil)
	deliveries := ui.NewSignalFunc[[]workspacereview.Delivery](nil, slices.Equal)
	go func() {
		files := linkedFiles(ctx, c.Workspace(), text)
		if len(files) > 0 {
			w.post(ctx, func() { deliveries.Set(files) })
		}
		if m.execution == "" || !slices.Contains(c.Hello.Capabilities, "turn.changes") {
			return
		}
		v, err := loadTurnChanges(ctx, c, id, m.execution, true)
		if err != nil || len(v.Files) == 0 && !v.Unverified {
			return
		}
		w.post(ctx, func() { changes.Set(v) })
	}()
	ui.DynamicOn(changes.Get, func(v *client.Changes) {
		if v == nil {
			return
		}
		plus, minus := 0, 0
		for _, file := range v.Files {
			plus += file.Added
			minus += file.Removed
		}
		show := func(name string) { w.showTurnChanges(v.ExecutionID, name) }
		ui.Column().Style(s.Padding(9, 12), s.Gap(3), s.Margin(7, 0), s.BorderWidth(1), s.BorderColor(line), s.Radius(14), s.Background(subtle)).Children(func() {
			ui.Row().Style(s.Align(s.Center), s.Gap(8)).Children(func() {
				ui.Icon(changesIcon).Style(s.Width(16), s.Height(16))
				ui.Text(fmt.Sprintf(tr("%d confirmed files"), len(v.Files))).Style(strong, s.Grow(1))
				ui.Text(fmt.Sprintf("+%d", plus)).Style(s.TextColor(okColor))
				ui.Text(fmt.Sprintf("−%d", minus)).Style(s.TextColor(danger))
			})
			if v.Unverified {
				ui.Text(tr("Other changes could not be verified.")).Style(muted)
			}
			for _, file := range v.Files[:min(len(v.Files), 4)] {
				ui.Button("").Label(file.Path).Style(flat, s.Gap(8), s.Padding(5, 4)).OnClick(func() { show(file.Path) }).Children(func() {
					ui.Text(file.Path).Style(ellipsis, s.Grow(1), s.FontSize(13))
					if file.Omitted != "" || file.Truncated {
						ui.Text(tr("Partial preview")).Style(muted)
					} else {
						ui.Text(fmt.Sprintf("+%d  −%d", file.Added, file.Removed)).Style(muted)
					}
				})
			}
			ui.Row().Style(s.Align(s.Center), s.Gap(5), s.Overflow(s.ScrollX)).Children(func() {
				ui.Button(tr("All changes")).Style(flat, muted, s.TextColor(accent)).OnClick(func() { show("") })
				ui.Button(tr("Trajectory")).Style(flat, muted).OnClick(func() { w.showTrace(m.key) })
				ui.Button(tr("Review workspace")).Style(flat, muted).Disabled(func() bool { return !w.canSubmit() }).OnClick(func() { w.analyze("review", "") })
				if c.Local() != nil {
					ui.Button("Git").Style(flat, muted).OnClick(func() { w.openPanel("git") })
					ui.Button(tr("Undo…")).Style(flat, muted).Disabled(func() bool { return v.Unverified || !w.canSubmit() || w.busy() }).OnClick(func() { w.reviewUndo(v) })
				}
			})
		})
	})
	ui.Dynamic(func() {
		files := deliveries.Get()
		if len(files) == 0 {
			return
		}
		ui.Text(tr("Linked files")).Style(muted, strong, s.Margin(8, 0, 2, 0))
		ui.ScrollView().Style(s.MaxHeight(158)).Children(func() {
			for _, d := range files {
				ui.Row().Style(s.Align(s.Center), s.Gap(6), s.Height(36), s.Background(subtle), s.Radius(9)).Children(func() {
					ui.Icon(documentIcon).Style(s.Width(16), s.Height(16), s.Margin(0, 5))
					ui.Button(d.Path).Style(flat, ellipsis, s.Grow(1), s.Justify(s.Start)).OnClick(func() { w.openDelivery(d) })
					ui.Text(fmt.Sprintf("%.1f KiB", float64(d.Size)/1024)).Style(muted)
					iconButton(tr("Copy path"), copyIcon, func() { w.ui.Clipboard().SetText(d.Absolute) })
					iconButton(tr("Show in folder"), folderIcon, func() {
						if current, err := c.Workspace().Delivery(url.PathEscape(d.Path)); err == nil {
							if err := mygo.Shell.RevealItem(current.Absolute); err != nil {
								w.notice.Set(err.Error())
							}
						} else {
							w.notice.Set(err.Error())
						}
					})
				})
			}
		})
	})
}
