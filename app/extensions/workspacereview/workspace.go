package workspacereview

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/afterlune/lune/app/tools"
)

// Workspace binds explicit user operations to an already opened local workspace.
// It is not a model tool or an RPC method.
type Workspace struct {
	dir, state string
	identity   os.FileInfo
}

func NewWorkspace(dir, state string, identity os.FileInfo) *Workspace {
	return &Workspace{dir: dir, state: state, identity: identity}
}

func (w *Workspace) root() (*os.Root, error) {
	if w == nil || w.identity == nil || !filepath.IsAbs(w.dir) || !filepath.IsAbs(w.state) {
		return nil, errors.New("local workspace unavailable")
	}
	root, err := os.OpenRoot(w.dir)
	if err != nil {
		return nil, err
	}
	info, err := root.Stat(".")
	if err != nil || !os.SameFile(w.identity, info) {
		root.Close()
		return nil, errors.New("workspace changed; reopen it")
	}
	return root, nil
}

func (w *Workspace) path(name string) (string, error) {
	if !fs.ValidPath(name) || name == "." || !utf8.ValidString(name) {
		return "", fs.ErrInvalid
	}
	local, err := filepath.Localize(name)
	if err != nil {
		return "", err
	}
	for _, part := range strings.Split(name, "/") {
		if strings.EqualFold(part, ".git") || strings.EqualFold(part, ".lune") {
			return "", fs.ErrPermission
		}
	}
	if _, blocked := tools.IsProtectedWriteTarget(filepath.Join(w.dir, local), tools.ResolveProtectedPaths(w.dir, w.state).FileWrite); blocked {
		return "", fs.ErrPermission
	}
	return local, nil
}

const maxEditorFile = 1 << 20

type Document struct {
	Text, Version string
	BOM           bool
}

var ErrChanged = errors.New("the file changed on disk")
var bom = []byte{0xef, 0xbb, 0xbf}

func (w *Workspace) Read(name string) (Document, error) {
	root, err := w.root()
	if err != nil {
		return Document{}, err
	}
	defer root.Close()
	local, err := w.path(name)
	if err != nil {
		return Document{}, err
	}
	return w.read(root, local)
}

func (w *Workspace) read(root *os.Root, local string) (Document, error) {
	info, err := root.Lstat(local)
	if err != nil {
		return Document{}, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxEditorFile {
		return Document{}, errors.New("editor requires a regular text file up to 1 MiB")
	}
	file, data, err := tools.ReviewFile(root, w.state, local)
	if err != nil {
		return Document{}, err
	}
	if file.Version == "" {
		return Document{}, fs.ErrNotExist
	}
	if len(data) > maxEditorFile || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return Document{}, errors.New("only UTF-8 text up to 1 MiB can be edited")
	}
	return Document{string(bytes.TrimPrefix(data, bom)), file.Version, bytes.HasPrefix(data, bom)}, nil
}

// Save never creates missing files and only publishes against the reviewed version.
func (w *Workspace) Save(ctx context.Context, name string, doc Document) (Document, error) {
	if doc.Version == "" || !utf8.ValidString(doc.Text) || strings.IndexByte(doc.Text, 0) >= 0 {
		return Document{}, fs.ErrInvalid
	}
	data := []byte(doc.Text)
	if doc.BOM {
		data = append(bytes.Clone(bom), data...)
	}
	if len(data) > maxEditorFile {
		return Document{}, errors.New("file exceeds the 1 MiB editor limit")
	}
	root, err := w.root()
	if err != nil {
		return Document{}, err
	}
	defer root.Close()
	local, err := w.path(name)
	if err != nil {
		return Document{}, err
	}
	before, err := w.read(root, local)
	if err != nil {
		return Document{}, err
	}
	if before.Version != doc.Version {
		return before, ErrChanged
	}
	if before.BOM != doc.BOM {
		return before, fs.ErrInvalid
	}
	if err = tools.ApplyReviewedFile(ctx, root, w.state, local, doc.Version, data); err != nil {
		if current, e := w.read(root, local); e == nil && current.Version != doc.Version {
			return current, ErrChanged
		}
		return Document{}, err
	}
	saved, err := w.read(root, local)
	if err != nil {
		return Document{}, fmt.Errorf("verify saved file: %w", err)
	}
	if saved.Text != doc.Text || saved.BOM != doc.BOM {
		return saved, ErrChanged
	}
	return saved, nil
}

func (w *Workspace) Directory(name string) (string, error) {
	root, err := w.root()
	if err != nil {
		return "", err
	}
	defer root.Close()
	if name == "" {
		return w.dir, nil
	}
	local, err := w.path(name)
	if err != nil {
		return "", err
	}
	target := filepath.Join(w.dir, local)
	resolved, err := filepath.EvalSymlinks(target)
	if err != nil || resolved != target {
		return "", fs.ErrPermission
	}
	info, err := root.Lstat(local)
	if err != nil || !info.IsDir() {
		return "", fs.ErrInvalid
	}
	return target, nil
}
