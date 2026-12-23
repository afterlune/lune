package tools

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	workspacefs "github.com/afterlune/lune/app/extensions/workspace"
)

// canonicalWorkspace resolves a workspace path to an absolute, symlink-free
// directory. Shared by every tool that touches the file system.
func canonicalWorkspace(workspace string) (string, error) {
	if workspace == "" {
		var err error
		workspace, err = os.Getwd()
		if err != nil {
			return "", fmt.Errorf("get current directory: %w", err)
		}
	}
	resolved, err := workspacefs.CanonicalPath(workspace)
	if err != nil {
		return "", fmt.Errorf("resolve workspace: %w", err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("stat workspace: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("workspace %q is not a directory", workspace)
	}
	return resolved, nil
}

// workspaceIdentity keeps built-in tools anchored to the current workspace
// directory handle and supports transactional rebinding after replacement.
type workspaceRootLease struct {
	root    *os.Root
	refs    int
	retired bool
}

type workspaceIdentity struct {
	mu     sync.Mutex
	root   *workspaceRootLease
	closed bool
}

func (identity *workspaceIdentity) acquireRoot() (*os.Root, func(), error) {
	if identity == nil {
		return nil, nil, errors.New("workspace root is unavailable")
	}
	identity.mu.Lock()
	if identity.closed || identity.root == nil {
		identity.mu.Unlock()
		return nil, nil, errors.New("workspace root is unavailable")
	}
	lease := identity.root
	lease.refs++
	root := lease.root
	identity.mu.Unlock()
	var once sync.Once
	return root, func() {
		once.Do(func() {
			var closeRoot bool
			identity.mu.Lock()
			lease.refs--
			if lease.retired && lease.refs == 0 && lease.root != nil {
				closeRoot = true
			}
			identity.mu.Unlock()
			if closeRoot {
				_ = lease.root.Close()
			}
		})
	}, nil
}

func (identity *workspaceIdentity) swapRoot(root *os.Root) {
	if identity == nil || root == nil {
		return
	}
	var closeRoot bool
	identity.mu.Lock()
	if identity.closed {
		identity.mu.Unlock()
		_ = root.Close()
		return
	}
	previous := identity.root
	identity.root = &workspaceRootLease{root: root}
	if previous != nil {
		previous.retired = true
		closeRoot = previous.refs == 0
	}
	identity.mu.Unlock()
	if closeRoot {
		_ = previous.root.Close()
	}
}

func (identity *workspaceIdentity) closeRoot() error {
	if identity == nil {
		return nil
	}
	identity.mu.Lock()
	if identity.closed {
		identity.mu.Unlock()
		return nil
	}
	identity.closed = true
	previous := identity.root
	identity.root = nil
	closeRoot := previous != nil && previous.refs == 0
	if previous != nil {
		previous.retired = true
	}
	identity.mu.Unlock()
	if closeRoot {
		return previous.root.Close()
	}
	return nil
}

// resolvedPath verifies that the path used by the sandbox still refers to the
// directory pinned by the registry's root handle.
func (identity *workspaceIdentity) resolvedPath() (string, error) {
	root, release, err := identity.acquireRoot()
	if err != nil {
		return "", err
	}
	defer release()
	pinned, err := root.Stat(".")
	if err != nil {
		return "", fmt.Errorf("inspect pinned workspace: %w", err)
	}
	path := root.Name()
	current, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("inspect workspace path: %w", err)
	}
	if !os.SameFile(pinned, current) {
		return "", errors.New("workspace path no longer refers to the pinned workspace")
	}
	return path, nil
}

// openWorkspaceRoot pins file operations to a resolved workspace directory.
func openWorkspaceRoot(workspace string) (*os.Root, error) {
	path, err := canonicalWorkspace(workspace)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, fmt.Errorf("open workspace root: %w", err)
	}
	openedInfo, err := root.Stat(".")
	if err != nil {
		root.Close()
		return nil, fmt.Errorf("inspect opened workspace root: %w", err)
	}
	if !openedInfo.IsDir() {
		root.Close()
		return nil, errors.New("opened workspace root is not a directory")
	}
	return root, nil
}

func workspaceRootForTool(workspace string, identity *workspaceIdentity) (*os.Root, func(), error) {
	if identity != nil {
		return identity.acquireRoot()
	}
	root, err := openWorkspaceRoot(workspace)
	if err != nil {
		return nil, nil, err
	}
	return root, func() { _ = root.Close() }, nil
}

// rootRelativePath converts a validated absolute workspace path to the name
// callers must use with the pinned os.Root handle.
func rootRelativePath(root *os.Root, absolutePath string) (string, error) {
	rootPath := root.Name()
	if !pathWithin(rootPath, absolutePath) {
		return "", errors.New("path resolves outside the workspace")
	}
	relative, err := filepath.Rel(rootPath, absolutePath)
	if err != nil {
		return "", fmt.Errorf("make workspace-relative path: %w", err)
	}
	return relative, nil
}

// resolveWorkspacePath validates a relative tool argument and returns its
// resolved path. It is a preflight check only; callers must perform the actual
// I/O through an os.Root handle to close the symlink replacement race.
func resolveWorkspacePath(workspace, requestedPath string, mustExist bool) (string, error) {
	root, err := canonicalWorkspace(workspace)
	if err != nil {
		return "", err
	}
	return resolveWorkspacePathAtRoot(root, requestedPath, mustExist)
}

// resolveWorkspacePathAtRoot validates a path against a root that has already
// been canonicalized, as with the root pinned by a default tool registry.
func resolveWorkspacePathAtRoot(root, requestedPath string, mustExist bool) (string, error) {
	if strings.TrimSpace(requestedPath) == "" {
		return "", errors.New("path must not be empty")
	}
	if filepath.IsAbs(requestedPath) {
		return "", errors.New("path must be relative to the workspace")
	}

	candidate := filepath.Clean(filepath.Join(root, requestedPath))
	if !pathWithin(root, candidate) {
		return "", fmt.Errorf("path %q escapes the workspace root %q; relative paths cannot access outside files. Please derive and provide the full absolute path (e.g. %q) to request a session directory grant", requestedPath, root, candidate)
	}
	if candidate == root {
		return "", errors.New("path refers to a directory; use glob without a pattern to inspect it")
	}
	resolved, err := filepath.EvalSymlinks(candidate)
	if err == nil {
		if !pathWithin(root, resolved) {
			return "", errors.New("path resolves outside the workspace")
		}
		info, statErr := os.Stat(resolved)
		if statErr != nil {
			return "", fmt.Errorf("stat path %q: %w", requestedPath, statErr)
		}
		if info.IsDir() {
			return "", errors.New("path refers to a directory; use glob without a pattern to inspect it")
		}
		if !info.Mode().IsRegular() {
			return "", errors.New("path does not refer to a regular file")
		}
		if mustExist {
			return resolved, nil
		}
		return resolved, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("resolve path %q: %w", requestedPath, err)
	}
	if mustExist {
		return "", fmt.Errorf("file %q does not exist", requestedPath)
	}
	if _, lstatErr := os.Lstat(candidate); lstatErr == nil {
		return "", errors.New("cannot write through an unresolved symlink")
	} else if !errors.Is(lstatErr, fs.ErrNotExist) {
		return "", fmt.Errorf("inspect path %q: %w", requestedPath, lstatErr)
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(candidate))
	if err != nil {
		return "", fmt.Errorf("parent directory for %q must exist: %w", requestedPath, err)
	}
	if !pathWithin(root, parent) {
		return "", errors.New("path resolves outside the workspace")
	}
	return filepath.Join(parent, filepath.Base(candidate)), nil
}

// resolveWorkspaceEntry preflights an existing workspace-relative path and
// returns its resolved name and metadata. An empty path or "." refers to the
// workspace root. Callers must use an os.Root handle for subsequent I/O.
func resolveWorkspaceEntry(workspace, requestedPath string) (string, fs.FileInfo, error) {
	root, err := canonicalWorkspace(workspace)
	if err != nil {
		return "", nil, err
	}
	return resolveWorkspaceEntryAtRoot(root, requestedPath)
}

// resolveWorkspaceEntryAtRoot resolves an existing entry against a root that
// has already been canonicalized.
func resolveWorkspaceEntryAtRoot(root, requestedPath string) (string, fs.FileInfo, error) {
	if strings.TrimSpace(requestedPath) == "" {
		requestedPath = "."
	}
	if filepath.IsAbs(requestedPath) {
		return "", nil, errors.New("path must be relative to the workspace")
	}

	candidate := filepath.Clean(filepath.Join(root, requestedPath))
	if !pathWithin(root, candidate) {
		return "", nil, fmt.Errorf("path %q escapes the workspace root %q; relative paths cannot access outside files. Please derive and provide the full absolute path (e.g. %q) to request a session directory grant", requestedPath, root, candidate)
	}
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil, fmt.Errorf("path %q does not exist", requestedPath)
		}
		return "", nil, fmt.Errorf("resolve path %q: %w", requestedPath, err)
	}
	if !pathWithin(root, resolved) {
		return "", nil, errors.New("path resolves outside the workspace")
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", nil, fmt.Errorf("stat path %q: %w", requestedPath, err)
	}
	return resolved, info, nil
}

func pathWithin(root, candidate string) bool {
	if filepath.Separator == '\\' {
		if !strings.EqualFold(filepath.VolumeName(root), filepath.VolumeName(candidate)) {
			return false
		}
	} else if filepath.VolumeName(root) != filepath.VolumeName(candidate) {
		return false
	}
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}
