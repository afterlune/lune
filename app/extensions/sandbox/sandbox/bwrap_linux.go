//go:build linux && (amd64 || arm64)

package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

var (
	bwrapDetectOnce sync.Once
	bwrapDetectInfo DiagnosticsInfo
)

func detectLinuxSandbox() DiagnosticsInfo {
	bwrapDetectOnce.Do(func() {
		info := DiagnosticsInfo{Backend: "landlock+seccomp"}
		bwrapPath, err := exec.LookPath("bwrap")
		if err != nil {
			info.BwrapUnavailableReason = "bwrap not found in PATH"
			bwrapDetectInfo = info
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		var stderr bytes.Buffer
		probe := exec.CommandContext(ctx, bwrapPath,
			"--ro-bind", "/", "/",
			"--unshare-user",
			"--unshare-pid",
			"--unshare-net",
			"--die-with-parent",
			"/bin/true",
		)
		probe.Stderr = &stderr
		if err := probe.Run(); err != nil {
			reason := strings.TrimSpace(stderr.String())
			if reason == "" {
				reason = err.Error()
			}
			info.BwrapPath = bwrapPath
			info.BwrapUnavailableReason = reason
			bwrapDetectInfo = info
			return
		}
		info.Backend = "bwrap+landlock+seccomp"
		info.BwrapAvailable = true
		info.BwrapPath = bwrapPath
		info.SubpathReadOnlySupport = true
		bwrapDetectInfo = info
	})
	return bwrapDetectInfo
}

func buildBwrapArgs(selfPath string, request publictool.CommandRequest, paths resolvedSandboxPaths) ([]string, error) {
	policy := request.Sandbox
	if policy.HostReadOnly && (policy.PermissionMode != "workspace" || (policy.ReadOnlyWorkspace && policy.Network)) {
		return nil, errors.New("invalid host read sandbox policy")
	}
	if err := validateReadOnlySandboxPolicy(policy); err != nil {
		return nil, err
	}
	args := []string{
		"--unshare-user",
		"--unshare-pid",
		"--unshare-ipc",
		"--die-with-parent",
		"--new-session",
	}
	if !policy.Network {
		args = append(args, "--unshare-net")
	}
	// A root bind must precede the pseudo filesystems below: a later root bind
	// masks /proc, /dev and /tmp. Device nodes come from --dev /dev instead of
	// individual device binds.
	switch {
	case policy.PermissionMode == "full-access":
		args = append(args, "--bind", "/", "/")
	case policy.HostReadOnly:
		args = append(args, "--ro-bind", "/", "/")
	}
	args = append(args, "--proc", "/proc", "--dev", "/dev")
	if !policy.HostReadOnly && policy.PermissionMode != "full-access" {
		args = append(args, "--tmpfs", "/tmp")
	}

	if policy.PermissionMode == "full-access" {
		var err error
		args, err = appendBwrapProtectedReadOnly(args, policy.ProtectedPaths)
		if err != nil {
			return nil, err
		}
		args = append(args, "--chdir", paths.Workspace, "--", selfPath, "exec")
		return args, nil
	}
	if policy.PermissionMode != "workspace" {
		return nil, fmt.Errorf("unsupported sandbox permission mode %q", policy.PermissionMode)
	}

	isolateRuntime := policy.IsolateHostRuntime || !policy.Network
	for _, runtimePath := range linuxRuntimeReadPaths(isolateRuntime) {
		if strings.HasPrefix(runtimePath, "/dev/") {
			// --dev /dev already provides writable /dev/null and device nodes.
			continue
		}
		args = appendBwrapRuntimeBind(args, runtimePath)
	}
	if policy.Network {
		if resolvedResolv, err := filepath.EvalSymlinks("/etc/resolv.conf"); err == nil {
			args = appendBwrapBindIfExists(args, "--ro-bind", filepath.Dir(resolvedResolv))
			args = appendBwrapBindIfExists(args, "--ro-bind", resolvedResolv)
		}
	}
	for _, toolchainPath := range policy.CommandToolchainPaths {
		if resolved, err := filepath.EvalSymlinks(toolchainPath); err == nil {
			args = appendBwrapBindIfExists(args, "--ro-bind", resolved)
		}
	}
	if resolvedSelf, err := filepath.EvalSymlinks(selfPath); err == nil {
		args = append(args, "--ro-bind", resolvedSelf, selfPath)
		if resolvedSelf != selfPath {
			args = append(args, "--ro-bind", resolvedSelf, resolvedSelf)
		}
	} else {
		args = append(args, "--ro-bind", selfPath, selfPath)
	}

	args = append(args, "--bind", paths.TempDir, paths.TempDir)
	if paths.CacheDir != "" && paths.CacheDir != paths.TempDir {
		args = append(args, "--bind", paths.CacheDir, paths.CacheDir)
	}
	visibleReadRoots := []string{paths.Workspace, paths.TempDir}
	if policy.HostReadOnly {
		visibleReadRoots = append(visibleReadRoots, "/")
	}
	if paths.CacheDir != "" {
		visibleReadRoots = append(visibleReadRoots, paths.CacheDir)
	}
	if policy.ReadOnlyWorkspace {
		args = append(args, "--ro-bind", paths.Workspace, paths.Workspace)
	} else {
		args = append(args, "--bind", paths.Workspace, paths.Workspace)
	}
	for _, grant := range policy.Grants {
		resolved, err := filepath.EvalSymlinks(grant.Path)
		if err != nil {
			return nil, fmt.Errorf("resolve granted path %q: %w", grant.Path, err)
		}
		if resolved == "/dev/null" {
			continue
		}
		modeFlag := "--ro-bind"
		if grant.Access == publictool.PathReadWrite {
			modeFlag = "--bind"
		} else if grant.Access != publictool.PathRead {
			return nil, fmt.Errorf("unsupported path grant access %q", grant.Access)
		}
		args = append(args, modeFlag, resolved, resolved)
		visibleReadRoots = append(visibleReadRoots, resolved)
	}
	if !policy.ReadOnlyWorkspace {
		var err error
		args, err = appendBwrapProtectedReadOnly(args, policy.ProtectedPaths)
		if err != nil {
			return nil, err
		}
	}
	if len(policy.DeniedReadPaths) > 0 {
		var err error
		args, err = appendBwrapDeniedReadMasks(args, visibleReadRoots, policy.DeniedReadPaths)
		if err != nil {
			return nil, err
		}
	}

	args = append(args, "--chdir", paths.Workspace, "--", selfPath, "exec")
	return args, nil
}

func appendBwrapRuntimeBind(args []string, path string) []string {
	info, err := os.Lstat(path)
	if err != nil {
		return args
	}
	if info.Mode()&os.ModeSymlink != 0 {
		if target, err := os.Readlink(path); err == nil {
			return append(args, "--symlink", target, path)
		}
		return args
	}
	return append(args, "--ro-bind", path, path)
}

func appendBwrapBindIfExists(args []string, flag, path string) []string {
	if _, err := os.Stat(path); err != nil {
		return args
	}
	return append(args, flag, path, path)
}

func appendBwrapProtectedReadOnly(args []string, protected []string) ([]string, error) {
	for _, path := range protected {
		resolved, _, exists, err := resolveExistingProtectedTarget(path)
		if err != nil {
			return nil, err
		}
		if !exists {
			continue
		}
		args = append(args, "--ro-bind", resolved, resolved)
	}
	return args, nil
}

func appendBwrapDeniedReadMasks(args []string, visibleRoots, deniedPaths []string) ([]string, error) {
	seenResolved := make(map[string]struct{}, len(deniedPaths))
	for _, denied := range deniedPaths {
		canonDenied := canonicalizeSandboxPath(denied)
		exposedHint := false
		for _, root := range visibleRoots {
			if sandboxPathWithin(root, filepath.Clean(denied)) || (canonDenied != "" && sandboxPathWithin(root, canonDenied)) {
				exposedHint = true
				break
			}
		}
		if !exposedHint {
			continue
		}
		resolved, info, exists, err := resolveExistingProtectedTarget(denied)
		if err != nil {
			return nil, err
		}
		if !exists {
			continue
		}
		exposed := false
		for _, root := range visibleRoots {
			if sandboxPathWithin(root, resolved) {
				exposed = true
				break
			}
		}
		if !exposed {
			continue
		}
		if _, dup := seenResolved[resolved]; dup {
			continue
		}
		seenResolved[resolved] = struct{}{}
		if info.IsDir() {
			args = append(args, "--tmpfs", resolved)
		} else {
			args = append(args, "--ro-bind", "/dev/null", resolved)
		}
	}
	return args, nil
}
