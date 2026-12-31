package workbench

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/afterlune/lune/desktop/internal/client"
	"github.com/afterlune/lune/desktop/internal/platform"
	"github.com/egoist/mygo"
)

func exportText(v *client.View) string {
	var out strings.Builder
	fmt.Fprintln(&out, "# "+sessionTitle(v.Session))
	for _, e := range v.Entries {
		if e.Item.Type != "message" || e.Item.Role != "user" && e.Item.Role != "assistant" {
			continue
		}
		raw := e.Item.Content
		if len(raw) == 0 {
			raw = e.Item.Parts
		}
		text, files := parts(raw, e.Item.Role == "user")
		if e.Item.Role == "user" {
			if internalPrompt(text) {
				continue
			}
			out.WriteString("\n## You\n\n")
		} else {
			out.WriteString("\n## Lune\n\n")
		}
		out.WriteString(text)
		out.WriteByte('\n')
		for _, a := range files {
			if a.isImage() {
				fmt.Fprintf(&out, "\n![Attachment](data:%s;base64,%s)\n", a.MediaType, base64.StdEncoding.EncodeToString(a.Data))
			} else {
				fmt.Fprintf(&out, "\n### %s\n\n%s\n", a.Name, a.Data)
			}
		}
	}
	return out.String()
}

func (w *Window) export(id string) {
	ctx := w.link
	request(w, ctx, func(ctx context.Context, c *client.Client) (string, error) {
		v, err := client.LoadView(ctx, c, id, "", nil)
		if err != nil {
			return "", err
		}
		return exportText(v), nil
	}, func(text string) {
		path, err := mygo.Dialog.Save(mygo.SaveDialogOptions{Title: tr("Export Markdown"), DefaultPath: "conversation.md", Filters: []mygo.FileFilter{{Name: "Markdown", Extensions: []string{"md"}}}})
		if err != nil {
			w.notice.Set(err.Error())
			return
		}
		if path == "" {
			return
		}
		go func() {
			err := platform.WritePrivate(path, []byte(text))
			w.post(ctx, func() {
				if err != nil {
					w.notice.Set(err.Error())
				} else {
					w.notice.Set(tr("Markdown exported"))
				}
			})
		}()
	})
}
