package workbench

import (
	"encoding/json"
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
)

type message struct {
	key, role string
	offset    int
	text      *ui.Signal[string]
	done      *ui.Signal[bool]
}

func content(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var text string
	if raw[0] == '"' {
		_ = json.Unmarshal(raw, &text)
		return text
	}
	var parts []struct{ Type, Text, Refusal string }
	if json.Unmarshal(raw, &parts) != nil {
		return ""
	}
	var out []string
	for _, p := range parts {
		switch {
		case p.Text != "":
			out = append(out, p.Text)
		case p.Refusal != "":
			out = append(out, p.Refusal)
		case p.Type == "image" || p.Type == "input_image":
			out = append(out, "[image]")
		}
	}
	return strings.Join(out, "\n")
}

func (w *Window) history() {
	ui.Column().Style(fill).Children(func() {
		ui.Show(func() bool { return len(w.rows.Get()) == 0 }, func() {
			ui.Column().Style(fill, s.Align(s.Center), s.Justify(s.Center), s.Gap(10)).Children(func() {
				ui.Text("Lune").Style(s.FontSize(32), s.FontWeight(s.Bold))
				ui.Show(func() bool { return w.dir.Get() == "" }, func() {
					ui.PrimaryButton("Open workspace").OnClick(w.choose)
				}, func() {
					ui.Text(w.status).Style(muted)
				})
			})
		}, func() {
			ui.List(w.rows, func(m *message) string { return m.key }, func(m *message, _ ui.ListRow) {
				ui.Row().Style(s.Grow(1), s.MinWidth(0), s.Justify(s.Center)).Children(func() {
					ui.Column().Style(s.Grow(1), s.MaxWidth(820), s.MinWidth(0)).Children(func() {
						if m.role == "user" {
							ui.Row().Style(s.Justify(s.End)).Children(func() {
								ui.Text(m.text).Selectable().Style(s.Background(tint), s.Padding(12, 16), s.Radius(14), s.MaxWidth(620))
							})
						} else {
							markdown.Stream(m.text, m.done, nil)
						}
					})
				})
			}).RowStyle(s.Padding(12, 26)).Style(fill).FollowEnd()
		})
	})
}
