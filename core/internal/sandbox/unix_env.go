//go:build linux || darwin

package sandbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	publictool "github.com/afterlune/lune/core/tool"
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
