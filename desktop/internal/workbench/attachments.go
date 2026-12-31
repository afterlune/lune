package workbench

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/transfer"
	"github.com/egoist/mygo/ui"
)

type attachment struct {
	Name      string `json:"name"`
	MediaType string `json:"mediaType"`
	Data      []byte `json:"data"`
}
type draft struct {
	settings map[string]any
	plan     bool
	text     string
	files    []attachment
}

var mediaTypes = map[string]string{
	".txt": "text/plain", ".md": "text/markdown", ".markdown": "text/markdown", ".csv": "text/csv",
	".png": "image/png", ".jpeg": "image/jpeg", ".jpg": "image/jpeg",
}

func (a attachment) isImage() bool { return strings.HasPrefix(a.MediaType, "image/") }
func (a attachment) valid() error {
	if a.Name == "" || a.Name == "." || a.Name == ".." || len(a.Name) > 255 || strings.ContainsAny(a.Name, "/\\") || strings.ContainsFunc(a.Name, unicode.IsControl) {
		return errors.New(tr("invalid attachment name"))
	}
	if a.MediaType == "" || mediaTypes[strings.ToLower(filepath.Ext(a.Name))] != a.MediaType {
		return errors.New("use TXT, Markdown, CSV, PNG or JPEG")
	}
	if a.isImage() {
		c, format, err := image.DecodeConfig(bytes.NewReader(a.Data))
		if len(a.Data) > 2<<20 || err != nil || "image/"+format != a.MediaType || c.Width < 1 || c.Height < 1 || max(c.Width, c.Height) > 8192 {
			return fmt.Errorf(tr("%s must be a valid image up to 2 MiB and 8192 pixels per side"), a.Name)
		}
	} else if len(a.Data) > 128<<10 || !utf8.Valid(a.Data) || bytes.IndexByte(a.Data, 0) >= 0 {
		return fmt.Errorf(tr("%s must be UTF-8 text up to 128 KiB"), a.Name)
	}
	return nil
}

func validate(files []attachment) error {
	size := 0
	for _, a := range files {
		if err := a.valid(); err != nil {
			return err
		}
		size += len(a.Data)
	}
	if len(files) > 5 || size > 4<<20 {
		return errors.New(tr("attach up to five files totalling at most 4 MiB"))
	}
	return nil
}

func readAttachment(path string) (attachment, error) {
	a := attachment{Name: filepath.Base(path), MediaType: mediaTypes[strings.ToLower(filepath.Ext(path))]}
	if a.MediaType == "" {
		return a, errors.New("use TXT, Markdown, CSV, PNG or JPEG")
	}
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		return a, errors.New(tr("choose a regular file"))
	}
	f, err := os.Open(path)
	if err != nil {
		return a, err
	}
	defer f.Close()
	limit := int64(128 << 10)
	if a.isImage() {
		limit = 2 << 20
	}
	a.Data, err = io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return a, err
	}
	return a, a.valid()
}

func (w *Window) chooseFiles() {
	paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{Title: tr("Add attachments"), Multiple: true, Filters: []mygo.FileFilter{{Name: tr("Text and images"), Extensions: []string{"md", "markdown", "txt", "csv", "png", "jpg", "jpeg"}}}})
	if err != nil {
		w.notice.Set(err.Error())
		return
	}
	w.attachPaths(paths)
}
func (w *Window) attachPaths(paths []string) {
	if len(paths) == 0 || w.session == nil {
		return
	}
	if len(paths)+len(w.files.Peek()) > 5 {
		w.notice.Set(tr("Attach up to five files."))
		return
	}
	ctx := w.session
	go func() {
		items := make([]attachment, 0, len(paths))
		for _, path := range paths {
			a, err := readAttachment(path)
			if err != nil {
				w.post(ctx, func() { w.notice.Set(err.Error()) })
				return
			}
			items = append(items, a)
		}
		w.post(ctx, func() { w.addFiles(items) })
	}()
}

func (w *Window) addFiles(files []attachment) {
	next := slices.Concat(w.files.Peek(), files)
	if err := validate(next); err != nil {
		w.notice.Set(err.Error())
		return
	}
	w.files.Set(next)
}

func (w *Window) importData(data transfer.Data) bool {
	if paths, err := data.Files(); err == nil && len(paths) > 0 {
		w.attachPaths(paths)
		return true
	}
	if b, err := data.Read(transfer.PNG); err == nil && len(b) > 0 {
		w.addFiles([]attachment{{Name: "pasted-image.png", MediaType: "image/png", Data: b}})
		return true
	}
	return false
}

func (w *Window) previewAttachment(a attachment) {
	if err := a.valid(); err != nil {
		w.notice.Set(err.Error())
		return
	}
	w.show(a.Name, 660, func() {
		if a.isImage() {
			if bitmap, err := ui.DecodeBitmap(a.Data); err == nil {
				ui.Image(bitmap).Style(s.Width(s.Fill), s.Height(380))
			} else {
				ui.Text(tr("Unable to decode image"))
			}
		} else {
			ui.ScrollView().Style(s.MaxHeight(350), s.MinHeight(60)).Children(func() { ui.Text(string(a.Data)).Selectable() })
		}
	})
}

func (w *Window) attachmentRow(files []attachment, editable bool) {
	if len(files) == 0 {
		return
	}
	ui.Column().Style(s.Gap(3)).Children(func() {
		for i, a := range files {
			ui.Row().Style(s.Align(s.Center), s.Gap(4), s.Height(26), s.MinWidth(0)).Children(func() {
				ui.Button("").Label(a.Name).Style(flat, s.Padding(4, 8), s.MinWidth(0), s.Background(side)).OnClick(func() { w.previewAttachment(a) }).Children(func() {
					ui.Text(a.Name).Style(ellipsis, s.MaxWidth(210), s.FontSize(12))
				})
				ui.Text(fmt.Sprintf("%.1f KiB", float64(len(a.Data))/1024)).Style(muted)
				if editable {
					iconButton(tr("Remove ")+a.Name, closeIcon, func() {
						w.files.Set(slices.Delete(slices.Clone(files), i, i+1))
					}).Style(s.Width(22), s.Height(22))
				}
			})
		}
	})
}

func sameFiles(x, y []attachment) bool {
	return slices.EqualFunc(x, y, func(a, b attachment) bool {
		return a.Name == b.Name && a.MediaType == b.MediaType && bytes.Equal(a.Data, b.Data)
	})
}

var clipIcon = shape("M8 12l7-7c4-4 9 1 5 5L10 20c-6 5-12-3-7-8l9-9M9 11l-2 2c-2 2 0 4 2 2l7-7")
