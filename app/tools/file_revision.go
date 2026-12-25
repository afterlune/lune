package tools

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/afterlune/lune"
	"github.com/afterlune/lune/app/internal/filelock"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

var errFileConflict = errors.New("file changed; read the current file before retrying")

type approvedFileKey struct{}

// Before authorization only inspect metadata, never open the file for reading.
func fileStamp(path string, info os.FileInfo) string {
	identity := "missing"
	if info != nil {
		identity = fmt.Sprintf("%s/%d/%d/%d", fileIdentity(info), info.Mode(), info.Size(), info.ModTime().UnixNano())
	}
	return fmt.Sprintf(";file=%x", sha256.Sum256([]byte(path+"\x00"+identity)))
}

func fileRevision(path string, info os.FileInfo, digest []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(append([]byte(fileStamp(path, info)), digest...)))
}

func revisionKey(ctx context.Context, path string) string {
	id := publictool.CallIdentityFromContext(ctx)
	return fmt.Sprintf("file:%x", sha256.Sum256([]byte(id.ExecutionID+"\x00"+path)))
}

type mutationKind uint8

const (
	partialEdit mutationKind = iota
	fullWrite
)

func (m *fileMutation) receipt(ctx context.Context) lune.PrivateReceipt {
	if m.published == "" || (m.kind == partialEdit && !m.observed) {
		return lune.PrivateReceipt{}
	}
	return lune.PrivateReceipt{Key: revisionKey(ctx, m.path), Value: m.published}
}

type fileMutation struct {
	kind                  mutationKind
	beforeHash, afterHash string
	observed              bool
	root                  *os.Root
	name, path, stateDir  string
	original              *os.File
	info                  os.FileInfo
	version               string
	published             string
}

func beginMutation(ctx context.Context, root *os.Root, name, path, stateDir string, kind mutationKind) (*fileMutation, error) {
	m := &fileMutation{kind: kind, root: root, name: name, path: path, stateDir: stateDir}
	info, err := root.Lstat(name)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if info != nil && !info.Mode().IsRegular() {
		return nil, errors.New("target must be a regular file")
	}
	if stamp, ok := ctx.Value(approvedFileKey{}).(string); ok && stamp != fileStamp(path, info) {
		return nil, errFileConflict
	}
	prior, seen := lune.PrivateValue(ctx, revisionKey(ctx, path))
	if info != nil {
		if kind == fullWrite && !seen {
			return nil, errors.New("cannot overwrite without a complete read_file result in this task; read the file or use edit_file")
		}
		file, err := root.Open(name)
		if err != nil {
			return nil, err
		}
		m.original, m.info = file, info
		m.version, err = m.inspect(ctx, file)
		if err != nil {
			file.Close()
			return nil, err
		}
	}
	if seen && prior != m.version {
		m.close()
		return nil, errFileConflict
	}
	m.observed = seen
	return m, nil
}

func (m *fileMutation) close() {
	if m.original != nil {
		_ = m.original.Close()
		m.original = nil
	}
}

func (m *fileMutation) inspect(ctx context.Context, f *os.File) (string, error) {
	stamp := fileStamp(m.path, m.info)
	check := func() error {
		info, err := f.Stat()
		if err != nil {
			return err
		}
		if !os.SameFile(m.info, info) || fileStamp(m.path, info) != stamp {
			return errFileConflict
		}
		return nil
	}
	if err := check(); err != nil {
		return "", err
	}
	h := sha256.New()
	buf := make([]byte, min(32<<10, max(1, m.info.Size())))
	if _, err := io.CopyBuffer(h, checkedReader{ctx, io.NewSectionReader(f, 0, m.info.Size())}, buf); err != nil {
		return "", err
	}
	if err := check(); err != nil {
		return "", err
	}
	digest := h.Sum(nil)
	if m.version == "" {
		m.beforeHash = fmt.Sprintf("%x", digest)
	}
	return fileRevision(m.path, m.info, digest), nil
}

type checkedReader struct {
	ctx context.Context
	src io.Reader
}

func (r checkedReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.src.Read(p)
}

// Bound the number of coordination files independently of workspace size.
// Only publication needs serialization. Do not hold a lock across approvals.
var commitLocks [64]sync.Mutex

func (m *fileMutation) publish(ctx context.Context, temp string, staged os.FileInfo, digest []byte) error {
	key := sha256.Sum256([]byte(m.path))[0] % 64
	commitLocks[key].Lock()
	defer commitLocks[key].Unlock()
	if m.stateDir != "" {
		lock, err := filelock.AcquireFileLockWithTimeout(filepath.Join(m.stateDir, fmt.Sprintf(".write-%02x.lock", key)), time.Second)
		if err != nil {
			return err
		}
		defer lock.Close()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	tmp, err := m.root.Lstat(temp)
	if err != nil || !os.SameFile(tmp, staged) || tmp.Size() != staged.Size() {
		return errFileConflict
	}
	if m.info == nil {
		// An exclusive link publishes all bytes at once without clobbering a
		// concurrent creator. Never fall back to an overwriting rename.
		if err := m.root.Link(temp, m.name); err != nil {
			if errors.Is(err, os.ErrExist) {
				return errFileConflict
			}
			return err
		}
		_ = m.root.Remove(temp)
	} else {
		current, err := m.root.Lstat(m.name)
		if err != nil || !os.SameFile(current, m.info) {
			return errFileConflict
		}
		f, err := m.root.Open(m.name)
		if err != nil {
			return err
		}
		v, err := m.inspect(ctx, f)
		_ = f.Close()
		if err != nil {
			return err
		}
		if v != m.version {
			return errFileConflict
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		// Non-cooperating writers can still race this last check and rename.
		current, err = m.root.Lstat(m.name)
		if err != nil || !os.SameFile(current, m.info) || fileStamp(m.path, current) != fileStamp(m.path, m.info) {
			return errFileConflict
		}
		if err := m.root.Rename(temp, m.name); err != nil {
			return err
		}
	}
	m.afterHash = fmt.Sprintf("%x", digest)
	// A successful publication stays successful even if the name was replaced
	// immediately afterwards. Only the staged object can yield a new revision.
	if info, err := m.root.Lstat(m.name); err == nil && os.SameFile(staged, info) {
		m.published = fileRevision(m.path, info, digest)
	}
	return nil
}

func prepareMutation(workspace, stateDir string, protected []string, path string, mustExist bool) (publictool.AuthorizationPrep, error) {
	resolved, err := resolveToolPath(workspace, path, pathFile, mustExist)
	if err != nil {
		return publictool.AuthorizationPrep{}, err
	}
	if matched, ok := IsProtectedWriteTarget(resolved.absolute, append(ResolveProtectedPaths(workspace, stateDir).FileWrite, protected...)); ok {
		return publictool.AuthorizationPrep{}, protectedWriteError(path, matched)
	}
	info, err := os.Lstat(resolved.absolute)
	if err != nil && (!errors.Is(err, os.ErrNotExist) || mustExist) {
		return publictool.AuthorizationPrep{}, err
	}
	prep := publictool.AuthorizationPrep{ExtraFingerprint: fileStamp(resolved.absolute, info)}
	if !resolved.internal {
		prep.PathGrant = &publictool.PathGrant{Path: resolved.scope, Access: publictool.PathReadWrite}
	}
	return prep, nil
}
