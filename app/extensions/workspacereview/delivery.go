package workspacereview

import (
	"errors"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// Delivery is an existing, workspace-local file explicitly linked in a reply.
// A link is never permission to execute it or open a network resource.
type Delivery struct {
	Path, Absolute string
	Size           int64
}

func (w *Workspace) Delivery(link string) (Delivery, error) {
	var zero Delivery
	name, err := url.PathUnescape(strings.TrimSpace(link))
	if err != nil || strings.HasPrefix(name, "//") || strings.HasPrefix(name, `\\`) {
		return zero, fs.ErrInvalid
	}
	if filepath.IsAbs(name) {
		name, err = filepath.Rel(w.dir, name)
		if err != nil {
			return zero, err
		}
	}
	name = filepath.ToSlash(strings.TrimPrefix(name, "./"))
	if strings.Contains(name, ":") {
		return zero, fs.ErrInvalid
	}
	local, err := w.path(name)
	if err != nil {
		return zero, err
	}
	root, err := w.root()
	if err != nil {
		return zero, err
	}
	defer root.Close()
	abs := filepath.Join(root.Name(), local)
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil || resolved != abs {
		return zero, fs.ErrPermission
	}
	info, err := root.Lstat(local)
	if err != nil || !info.Mode().IsRegular() {
		return zero, fs.ErrInvalid
	}
	return Delivery{name, abs, info.Size()}, nil
}

func (w *Workspace) DeliveryImage(d Delivery) ([]byte, error) {
	v, err := w.Delivery(url.PathEscape(d.Path))
	if err != nil || v != d || v.Size > 2<<20 {
		return nil, errors.New("image unavailable or exceeds 2 MiB")
	}
	root, err := w.root()
	if err != nil {
		return nil, err
	}
	defer root.Close()
	name := filepath.FromSlash(v.Path)
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() {
		return nil, fs.ErrInvalid
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	post, err := f.Stat()
	if err != nil || !os.SameFile(info, post) {
		return nil, fs.ErrInvalid
	}
	data, err := io.ReadAll(io.LimitReader(f, v.Size+1))
	if err != nil || int64(len(data)) != v.Size {
		return nil, fs.ErrInvalid
	}
	return data, nil
}
