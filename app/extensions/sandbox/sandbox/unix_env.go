//go:build linux || darwin

package sandbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"golang.org/x/sys/unix"
)

type resolvedSandboxPaths struct {
	Workspace string
	TempDir   string
	CacheDir  string
	HomeDir   string
}

func resolveSandboxPaths(request publictool.CommandRequest) (resolvedSandboxPaths, error) {
	workspace, err := filepath.EvalSymlinks(request.Workspace)
	if err != nil {
		return resolvedSandboxPaths{}, fmt.Errorf("resolve sandbox workspace: %w", err)
	}
	if request.Sandbox.TempDir == "" {
		return resolvedSandboxPaths{}, errors.New("sandbox temporary directory is required")
	}
	tempDir, err := filepath.EvalSymlinks(request.Sandbox.TempDir)
	if err != nil {
		return resolvedSandboxPaths{}, fmt.Errorf("resolve sandbox temporary directory: %w", err)
	}
	homeDir := tempDir
	if request.Sandbox.PermissionMode == "full-access" && request.Sandbox.HomeDir != "" {
		homeDir, err = filepath.EvalSymlinks(request.Sandbox.HomeDir)
		if err != nil {
			return resolvedSandboxPaths{}, fmt.Errorf("resolve full-access home directory: %w", err)
		}
	}
	cacheDir := tempDir
	if request.Sandbox.CacheDir != "" {
		cacheDir, err = filepath.EvalSymlinks(request.Sandbox.CacheDir)
		if err != nil {
			return resolvedSandboxPaths{}, fmt.Errorf("resolve sandbox cache directory: %w", err)
		}
	}
	if err := prepareSandboxDirectories(tempDir, cacheDir); err != nil {
		return resolvedSandboxPaths{}, fmt.Errorf("prepare sandbox cache directories: %w", err)
	}
	return resolvedSandboxPaths{
		Workspace: workspace,
		TempDir:   tempDir,
		CacheDir:  cacheDir,
		HomeDir:   homeDir,
	}, nil
}

func prepareSandboxDirectories(tempDir, cacheDir string) error {
	for _, directory := range []string{
		filepath.Join(tempDir, "go-tmp"),
		filepath.Join(cacheDir, "go-build"),
		filepath.Join(cacheDir, "go-mod"),
		filepath.Join(cacheDir, "xdg"),
	} {
		if err := os.MkdirAll(directory, 0700); err != nil {
			return fmt.Errorf("create %q: %w", directory, err)
		}
	}
	return nil
}

func sandboxEnvironment(tempDir, cacheDir, homeDir string, toolchainRoots []string) []string {
	if cacheDir == "" {
		cacheDir = tempDir
	}
	basePath := "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	if runtime.GOOS == "darwin" {
		basePath = "/opt/homebrew/bin:/opt/homebrew/sbin:" + basePath
	}
	path := appendSearchPaths(basePath, commandToolchainSearchPaths(toolchainRoots), ":")
	return []string{
		"PATH=" + path, "HOME=" + homeDir, "TMPDIR=" + tempDir, "TEMP=" + tempDir,
		"GOCACHE=" + filepath.Join(cacheDir, "go-build"), "GOTMPDIR=" + filepath.Join(tempDir, "go-tmp"), "GOMODCACHE=" + filepath.Join(cacheDir, "go-mod"),
		"XDG_CACHE_HOME=" + filepath.Join(cacheDir, "xdg"), "LANG=C.UTF-8",
	}
}

func killProcessGroup(pid int) error {
	err := unix.Kill(-pid, unix.SIGKILL)
	if errors.Is(err, unix.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}

func validateReadOnlySandboxPolicy(policy publictool.SandboxPolicy) error {
	if !policy.ReadOnlyWorkspace && !policy.HostReadOnly {
		return nil
	}
	if policy.PermissionMode == "full-access" {
		return errors.New("read-only workspace cannot run in full-access sandbox mode")
	}
	for _, grant := range policy.Grants {
		if policy.ReadOnlyWorkspace && grant.Access == publictool.PathReadWrite {
			return fmt.Errorf("read-write path grant %q is forbidden when workspace is read-only", grant.Path)
		}
	}
	if len(policy.DeniedReadPaths) > 0 {
		canonWS := canonicalizeSandboxPath(policy.Workspace)
		cleanWS := filepath.Clean(policy.Workspace)
		for _, denied := range policy.DeniedReadPaths {
			canonDenied := canonicalizeSandboxPath(denied)
			cleanDenied := filepath.Clean(denied)
			if sandboxPathWithin(canonDenied, canonWS) || (policy.Workspace != "" && sandboxPathWithin(cleanDenied, cleanWS)) {
				return fmt.Errorf("Plan shell cannot run when workspace %q is inside sensitive credential path %q", policy.Workspace, denied)
			}
			for _, grant := range policy.Grants {
				canonGrant := canonicalizeSandboxPath(grant.Path)
				cleanGrant := filepath.Clean(grant.Path)
				if sandboxPathWithin(canonDenied, canonGrant) || (grant.Path != "" && sandboxPathWithin(cleanDenied, cleanGrant)) {
					return fmt.Errorf("Plan shell cannot run with grant %q inside sensitive credential path %q", grant.Path, denied)
				}
			}
		}
	}
	return nil
}

func resolveExistingProtectedTarget(path string) (string, os.FileInfo, bool, error) {
	if strings.TrimSpace(path) == "" {
		return "", nil, false, nil
	}
	_, lstatErr := os.Lstat(path)
	if lstatErr != nil {
		if errors.Is(lstatErr, os.ErrNotExist) || errors.Is(lstatErr, syscall.ENOTDIR) {
			return "", nil, false, nil
		}
		return "", nil, false, fmt.Errorf("inspect protected path %q: %w", path, lstatErr)
	}
	resolved, evalErr := filepath.EvalSymlinks(path)
	if evalErr != nil {
		return "", nil, false, fmt.Errorf("resolve protected path %q: %w", path, evalErr)
	}
	info, statErr := os.Stat(resolved)
	if statErr != nil {
		return "", nil, false, fmt.Errorf("stat protected path %q: %w", path, statErr)
	}
	return resolved, info, true, nil
}

func canonicalizeSandboxPath(path string) string {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return ""
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return filepath.Clean(trimmed)
	}
	abs = filepath.Clean(abs)
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	var tail []string
	cur := abs
	for {
		parent := filepath.Dir(cur)
		base := filepath.Base(cur)
		if parent == cur {
			break
		}
		tail = append(tail, base)
		if resolved, err := filepath.EvalSymlinks(parent); err == nil {
			out := resolved
			for i := len(tail) - 1; i >= 0; i-- {
				out = filepath.Join(out, tail[i])
			}
			return filepath.Clean(out)
		}
		cur = parent
	}
	return abs
}

func sandboxPathWithin(root, target string) bool {
	if root == "" || target == "" {
		return false
	}
	cleanRoot := filepath.Clean(root)
	cleanTarget := filepath.Clean(target)
	rel, err := filepath.Rel(cleanRoot, cleanTarget)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}
