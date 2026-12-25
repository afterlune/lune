package tools

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// ReviewedFile identifies a regular file at a particular workspace path.
// The zero value is the expected state of a path that did not exist.
type ReviewedFile struct {
	Version string
	Hash    string
	Mode    os.FileMode
}

func reviewedPath(workspace, state, name string) (string, error) {
	if !filepath.IsLocal(name) || filepath.Clean(name) != name || name == "." {
		return "", errors.New("expected a workspace relative path")
	}
	for _, part := range strings.Split(filepath.ToSlash(name), "/") {
		if strings.EqualFold(part, ".git") || strings.EqualFold(part, ".lune") {
			return "", errors.New("protected metadata path")
		}
	}
	abs := filepath.Join(workspace, name)
	if matched, ok := IsProtectedWriteTarget(abs, ResolveProtectedPaths(workspace, state).FileWrite); ok {
		return "", protectedWriteError(name, matched)
	}
	return abs, nil
}

// ReviewFile reads one bounded snapshot. The version includes filesystem
// identity as well as the digest, matching the normal edit and write paths.
func ReviewFile(root *os.Root, state, name string) (ReviewedFile, []byte, error) {
	var zero ReviewedFile
	abs, err := reviewedPath(root.Name(), state, name)
	if err != nil {
		return zero, nil, err
	}
	info, err := root.Lstat(name)
	if os.IsNotExist(err) {
		return zero, nil, nil
	}
	if err != nil {
		return zero, nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > 64<<20 {
		return zero, nil, fmt.Errorf("unsupported file %q (requires regular file up to 64 MiB)", name)
	}
	if path, e := filepath.EvalSymlinks(abs); e != nil || path != abs {
		return zero, nil, errors.New("unexpected symlink in reviewed path")
	}
	file, err := root.Open(name)
	if err != nil {
		return zero, nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, info.Size()+1))
	if err != nil {
		return zero, nil, err
	}
	post, err := file.Stat()
	if err != nil || !os.SameFile(info, post) || int64(len(data)) != info.Size() || fileStamp(abs, info) != fileStamp(abs, post) {
		return zero, nil, errFileConflict
	}
	sum := sha256.Sum256(data)
	return ReviewedFile{Version: fileRevision(abs, info, sum[:]), Hash: fmt.Sprintf("%x", sum), Mode: info.Mode().Perm()}, data, nil
}

// ApplyReviewedFile is for explicit host-side publication, never model calls.
func ApplyReviewedFile(ctx context.Context, root *os.Root, state, name, version string, data []byte) error {
	abs, err := reviewedPath(root.Name(), state, name)
	if err != nil {
		return err
	}
	resolved, err := resolveToolPath(root.Name(), name, pathFile, false)
	if err != nil || resolved.absolute != abs || !resolved.internal {
		return errors.New("reviewed destination is unavailable or redirected")
	}
	m, err := beginMutation(ctx, root, name, abs, state, partialEdit)
	if err != nil {
		return err
	}
	m.close()
	if m.version != version {
		return errFileConflict
	}
	return m.replace(ctx, func(w io.Writer) error { _, err := w.Write(data); return err })
}
