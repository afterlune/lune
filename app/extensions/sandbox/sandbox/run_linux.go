//go:build linux && (amd64 || arm64)

package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
	"unsafe"

	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"golang.org/x/sys/unix"
)

const (
	landlockCreateRulesetVersion = 1
	landlockRulePathBeneath      = 1
	minLandlockTruncateABI       = 3
)

func runPlatform(ctx context.Context, request publictool.CommandRequest, output io.Writer) error {
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate sandbox helper: %w", err)
	}
	info := detectLinuxSandbox()
	wire := HelperRequest{ProtocolVersion: HelperProtocolVersion, CommandRequest: request}
	var command *exec.Cmd
	if request.Terminal != nil && !info.BwrapAvailable {
		return errors.New("interactive terminal requires bubblewrap")
	}
	if info.BwrapAvailable {
		paths, err := resolveSandboxPaths(request)
		if err != nil {
			return err
		}
		bwrapArgs, err := buildBwrapArgs(self, request, paths)
		if err != nil {
			return err
		}
		wire.NetNSIsolated = !request.Sandbox.Network
		wire.MountNSActive = true
		command = exec.CommandContext(ctx, info.BwrapPath, bwrapArgs...)
	} else {
		paths, err := resolveSandboxPaths(request)
		if err != nil {
			return err
		}
		if err := validateLandlockFallbackPolicy(request.Sandbox, paths.Workspace, paths.TempDir, paths.CacheDir); err != nil {
			if info.BwrapUnavailableReason != "" {
				return fmt.Errorf("%w (Bubblewrap unavailable: %s)", err, info.BwrapUnavailableReason)
			}
			return err
		}
		command = exec.CommandContext(ctx, self, "exec")
	}
	encoded, err := json.Marshal(wire)
	if err != nil {
		return fmt.Errorf("encode sandbox child request: %w", err)
	}
	command.Stdin = bytes.NewReader(append(encoded, '\n'))
	command.Stdout, command.Stderr = output, output
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	command.Cancel = func() error {
		if command.Process == nil {
			return os.ErrProcessDone
		}
		return killProcessGroup(command.Process.Pid)
	}
	command.WaitDelay = time.Second
	if err := command.Start(); err != nil {
		return fmt.Errorf("start restricted sandbox child: %w", err)
	}
	err = command.Wait()
	// The restricted child is the process-group leader. Remove any commands it
	// left behind after it exits; the supervisor remains outside that group.
	_ = unix.Kill(-command.Process.Pid, unix.SIGKILL)
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return &ExitError{Code: exit.ExitCode()}
		}
		return err
	}
	return nil
}

func platformDiagnostics() DiagnosticsInfo {
	return detectLinuxSandbox()
}

func runChild(request publictool.CommandRequest, netNSIsolated, mountNSActive bool) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	paths, err := resolveSandboxPaths(request)
	if err != nil {
		return err
	}
	if err := os.Chdir(paths.Workspace); err != nil {
		return fmt.Errorf("enter sandbox workspace: %w", err)
	}
	if request.Sandbox.MinimalRuntime {
		for i := range request.Sandbox.CommandToolchainPaths {
			root := minimalToolchainPath(i)
			request.Sandbox.CommandToolchainPaths[i] = root
			request.Sandbox.Grants = append(request.Sandbox.Grants, publictool.PathGrant{Path: root, Access: publictool.PathRead})
		}
	}
	env := sandboxEnvironment(paths.TempDir, paths.CacheDir, paths.HomeDir, request.Sandbox.CommandToolchainPaths)
	if request.Sandbox.MinimalRuntime {
		env[0] = "PATH=" + appendSearchPaths("", append(commandToolchainSearchPaths(request.Sandbox.CommandToolchainPaths), "/usr/bin", "/bin"), ":")
		env = append(env, "GOTOOLCHAIN=local", "GOPROXY=off", "CGO_ENABLED=0")
	}
	if request.Terminal != nil {
		if !mountNSActive || !netNSIsolated || !request.Sandbox.ReadOnlyWorkspace || request.Sandbox.HostReadOnly {
			return errors.New("terminal isolation unavailable")
		}
		// stdin carried the private launch request. Only the restricted child
		// receives the slave as stdin, after parsing that request.
		if err := unix.Dup3(1, 0, 0); err != nil {
			return err
		}
		if _, err := unix.Setsid(); err != nil && unix.Getpgrp() != os.Getpid() {
			return err
		}
		if err := unix.IoctlSetInt(0, unix.TIOCSCTTY, 0); err != nil {
			return fmt.Errorf("attach terminal: %w", err)
		}
		env = append(env, "TERM=xterm-256color")
	}
	if err := applyLandlock(request.Sandbox, paths.Workspace, paths.TempDir, paths.CacheDir, mountNSActive); err != nil {
		return fmt.Errorf("install Landlock policy: %w", err)
	}
	if err := installSeccomp(request.Sandbox.Network); err != nil {
		return fmt.Errorf("install seccomp policy: %w", err)
	}
	if request.Sandbox.MinimalRuntime {
		// The offline sandbox cannot launch Go's telemetry child. Use the
		// temporary home only, after enforcing the filesystem restrictions.
		dir := filepath.Join(paths.HomeDir, ".config", "go", "telemetry")
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, "mode"), []byte("off\n"), 0600); err != nil {
			return err
		}
	}
	if err := unix.Exec(CommandShell(), []string{CommandShell(), "-c", request.Command}, env); err != nil {
		return fmt.Errorf("execute sandbox command: %w", err)
	}
	return nil
}

func validateLandlockABI(abi uintptr) error {
	if abi < minLandlockTruncateABI {
		return fmt.Errorf("Landlock ABI %d is insufficient: ABI %d or later is required to restrict file truncation (LANDLOCK_ACCESS_FS_TRUNCATE)", abi, minLandlockTruncateABI)
	}
	return nil
}

func validateLandlockFallbackPolicy(policy publictool.SandboxPolicy, workspace, tempDir, cacheDir string) error {
	if len(policy.DeniedReadPaths) > 0 {
		if err := ensureLandlockDoesNotExposeDenied(workspace, policy.Grants, policy.DeniedReadPaths); err != nil {
			return err
		}
	}
	if len(policy.ProtectedPaths) > 0 {
		if err := ensureLandlockProtectsProtectedPaths(policy, workspace, tempDir, cacheDir); err != nil {
			return err
		}
	}
	return nil
}

func ensureLandlockProtectsProtectedPaths(policy publictool.SandboxPolicy, workspace, tempDir, cacheDir string) error {
	var writableRoots []string
	switch policy.PermissionMode {
	case "full-access":
		writableRoots = append(writableRoots, "/")
	case "workspace":
		if !policy.ReadOnlyWorkspace {
			writableRoots = append(writableRoots, canonicalizeSandboxPath(workspace))
		}
		if tempDir != "" {
			writableRoots = append(writableRoots, canonicalizeSandboxPath(tempDir))
		}
		if cacheDir != "" {
			writableRoots = append(writableRoots, canonicalizeSandboxPath(cacheDir))
		}
		for _, grant := range policy.Grants {
			if grant.Access != publictool.PathReadWrite {
				continue
			}
			writableRoots = append(writableRoots, canonicalizeSandboxPath(grant.Path))
			if resolved, err := filepath.EvalSymlinks(grant.Path); err == nil {
				writableRoots = append(writableRoots, canonicalizeSandboxPath(resolved))
			}
		}
	default:
		return fmt.Errorf("unsupported sandbox permission mode %q", policy.PermissionMode)
	}

	for _, protected := range policy.ProtectedPaths {
		resolved, _, exists, err := resolveExistingProtectedTarget(protected)
		if err != nil {
			return err
		}
		candidates := []string{canonicalizeSandboxPath(protected)}
		if exists && resolved != "" {
			canonResolved := canonicalizeSandboxPath(resolved)
			if canonResolved != candidates[0] {
				candidates = append(candidates, canonResolved)
			}
		}
		for _, candidate := range candidates {
			if candidate == "" {
				continue
			}
			for _, root := range writableRoots {
				if root == "" {
					continue
				}
				if sandboxPathWithin(root, candidate) || sandboxPathWithin(candidate, root) {
					return fmt.Errorf("protected path %q cannot be enforced under writable path %q without Bubblewrap mount isolation", protected, root)
				}
			}
		}
	}
	return nil
}

func applyLandlock(policy publictool.SandboxPolicy, workspace, tempDir, cacheDir string, mountNSActive bool) error {
	if err := validateReadOnlySandboxPolicy(policy); err != nil {
		return err
	}
	if !mountNSActive {
		if err := validateLandlockFallbackPolicy(policy, workspace, tempDir, cacheDir); err != nil {
			return err
		}
	}
	abi, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, landlockCreateRulesetVersion)
	if errno != 0 {
		return fmt.Errorf("Landlock is unavailable: %w", errno)
	}
	if mountNSActive {
		// Bubblewrap's read-only bind mounts already reject truncation and
		// writes. Landlock is an additional layer here and does not need the
		// truncate access right introduced by ABI 3.
		if abi < 1 {
			return errors.New("Landlock ABI 1 or later is required")
		}
	} else if err := validateLandlockABI(abi); err != nil {
		return err
	}

	handled := landlockFilesystemRights(abi)
	attr := unix.LandlockRulesetAttr{Handled_access_fs: handled}
	ruleset, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET,
		uintptr(unsafe.Pointer(&attr)), unsafe.Sizeof(attr.Handled_access_fs), 0)
	if errno != 0 {
		return fmt.Errorf("create Landlock ruleset: %w", errno)
	}
	defer unix.Close(int(ruleset))

	readOnly := landlockReadOnlyRights()
	readWrite := handled
	paths := make(map[string]uint64)
	if policy.PermissionMode == "full-access" {
		paths["/"] = readWrite
	} else if policy.PermissionMode == "workspace" {
		workspaceAccess := readWrite
		if policy.ReadOnlyWorkspace {
			workspaceAccess = readOnly
		}
		paths[workspace] = workspaceAccess
		paths[tempDir] = readWrite
		if cacheDir != "" {
			paths[cacheDir] = readWrite
		}
		for _, path := range linuxRuntimeReadPaths(policy.IsolateHostRuntime || !policy.Network) {
			paths[path] = readOnly
			if resolved, err := filepath.EvalSymlinks(path); err == nil && resolved != path {
				paths[resolved] = readOnly
			}
		}
		if policy.Network {
			if resolvedResolv, err := filepath.EvalSymlinks("/etc/resolv.conf"); err == nil {
				paths[resolvedResolv] = readOnly
				paths[filepath.Dir(resolvedResolv)] = readOnly
			}
		}
		if policy.HostReadOnly && (mountNSActive || len(policy.DeniedReadPaths) == 0) {
			paths["/"] = readOnly
		}
	} else {
		return fmt.Errorf("unsupported sandbox permission mode %q", policy.PermissionMode)
	}
	for _, grant := range policy.Grants {
		resolved, err := filepath.EvalSymlinks(grant.Path)
		if err != nil {
			return fmt.Errorf("resolve granted path %q: %w", grant.Path, err)
		}
		access := readOnly
		if grant.Access == publictool.PathReadWrite {
			access = readWrite
		} else if grant.Access != publictool.PathRead {
			return fmt.Errorf("unsupported path grant access %q", grant.Access)
		}
		paths[resolved] = access
	}

	// Keep the isolated null device writable even with overlapping read grants.
	paths["/dev/null"] = readWrite
	for path, access := range paths {
		if err := addLandlockPathRule(int(ruleset), path, access); err != nil {
			return err
		}
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("set no_new_privs: %w", err)
	}
	if _, _, errno := unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, uintptr(ruleset), 0, 0); errno != 0 {
		return fmt.Errorf("restrict process with Landlock: %w", errno)
	}
	return nil
}

func landlockFilesystemRights(abi uintptr) uint64 {
	rights := uint64(unix.LANDLOCK_ACCESS_FS_EXECUTE | unix.LANDLOCK_ACCESS_FS_WRITE_FILE |
		unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_READ_DIR |
		unix.LANDLOCK_ACCESS_FS_REMOVE_DIR | unix.LANDLOCK_ACCESS_FS_REMOVE_FILE |
		unix.LANDLOCK_ACCESS_FS_MAKE_CHAR | unix.LANDLOCK_ACCESS_FS_MAKE_DIR |
		unix.LANDLOCK_ACCESS_FS_MAKE_REG | unix.LANDLOCK_ACCESS_FS_MAKE_SOCK |
		unix.LANDLOCK_ACCESS_FS_MAKE_FIFO | unix.LANDLOCK_ACCESS_FS_MAKE_BLOCK |
		unix.LANDLOCK_ACCESS_FS_MAKE_SYM)
	if abi >= 2 {
		rights |= unix.LANDLOCK_ACCESS_FS_REFER
	}
	if abi >= 3 {
		rights |= unix.LANDLOCK_ACCESS_FS_TRUNCATE
	}
	if abi >= 5 {
		rights |= unix.LANDLOCK_ACCESS_FS_IOCTL_DEV
	}
	if abi >= 9 {
		rights |= unix.LANDLOCK_ACCESS_FS_RESOLVE_UNIX
	}
	return rights
}

func landlockReadOnlyRights() uint64 {
	return unix.LANDLOCK_ACCESS_FS_EXECUTE | unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_READ_DIR
}

func addLandlockPathRule(ruleset int, path string, access uint64) error {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("inspect allowed path %q: %w", path, err)
	}
	if !info.IsDir() {
		access &^= unix.LANDLOCK_ACCESS_FS_READ_DIR | unix.LANDLOCK_ACCESS_FS_REMOVE_DIR |
			unix.LANDLOCK_ACCESS_FS_REMOVE_FILE | unix.LANDLOCK_ACCESS_FS_MAKE_CHAR |
			unix.LANDLOCK_ACCESS_FS_MAKE_DIR | unix.LANDLOCK_ACCESS_FS_MAKE_REG |
			unix.LANDLOCK_ACCESS_FS_MAKE_SOCK | unix.LANDLOCK_ACCESS_FS_MAKE_FIFO |
			unix.LANDLOCK_ACCESS_FS_MAKE_BLOCK | unix.LANDLOCK_ACCESS_FS_MAKE_SYM |
			unix.LANDLOCK_ACCESS_FS_REFER
	}
	fd, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return fmt.Errorf("open allowed path %q: %w", path, err)
	}
	defer unix.Close(fd)
	attr := unix.LandlockPathBeneathAttr{Allowed_access: access, Parent_fd: int32(fd)}
	if _, _, errno := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE,
		uintptr(ruleset), landlockRulePathBeneath, uintptr(unsafe.Pointer(&attr)), 0, 0, 0); errno != 0 {
		return fmt.Errorf("add Landlock rule for %q: %w", path, errno)
	}
	return nil
}

func linuxRuntimeReadPaths(isolateHostRuntime bool) []string {
	paths := []string{
		"/usr", "/usr/local", "/bin", "/sbin", "/lib", "/lib64", "/opt",
		"/etc", "/mnt/wsl", "/var/lib/apt", "/var/cache",
		"/dev/null", "/dev/zero", "/dev/random", "/dev/urandom",
	}
	if !isolateHostRuntime {
		paths = append(paths, "/run", "/var/run")
	}
	return paths
}

func ensureLandlockDoesNotExposeDenied(workspace string, grants []publictool.PathGrant, deniedPaths []string) error {
	exposedRoots := []string{canonicalizeSandboxPath(workspace)}
	for _, grant := range grants {
		exposedRoots = append(exposedRoots, canonicalizeSandboxPath(grant.Path))
	}
	for _, denied := range deniedPaths {
		canonDenied := canonicalizeSandboxPath(denied)
		if canonDenied == "" {
			continue
		}
		for _, root := range exposedRoots {
			if root == "" {
				continue
			}
			if sandboxPathWithin(root, canonDenied) || sandboxPathWithin(canonDenied, root) {
				return fmt.Errorf("Plan shell cannot expose %q overlapping sensitive credential path %q without Bubblewrap mount isolation", root, canonDenied)
			}
		}
	}
	return nil
}

func installSeccomp(network bool) error {
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("set no_new_privs: %w", err)
	}
	blocked := []uint32{
		unix.SYS_PTRACE, unix.SYS_MOUNT, unix.SYS_UMOUNT2, unix.SYS_PIVOT_ROOT, unix.SYS_CHROOT,
		unix.SYS_UNSHARE, unix.SYS_SETNS, unix.SYS_OPEN_TREE, unix.SYS_MOVE_MOUNT, unix.SYS_FSOPEN,
		unix.SYS_FSCONFIG, unix.SYS_FSMOUNT, unix.SYS_MOUNT_SETATTR, unix.SYS_BPF, unix.SYS_PERF_EVENT_OPEN,
		unix.SYS_KEXEC_LOAD, unix.SYS_KEXEC_FILE_LOAD, unix.SYS_INIT_MODULE, unix.SYS_FINIT_MODULE,
		unix.SYS_DELETE_MODULE, unix.SYS_OPEN_BY_HANDLE_AT, unix.SYS_KEYCTL, unix.SYS_ADD_KEY,
		unix.SYS_REQUEST_KEY, unix.SYS_REBOOT, unix.SYS_SWAPON, unix.SYS_SWAPOFF,
		unix.SYS_PROCESS_VM_READV, unix.SYS_PROCESS_VM_WRITEV,
		unix.SYS_PIDFD_GETFD, unix.SYS_CAPSET, unix.SYS_SETUID, unix.SYS_SETREUID, unix.SYS_SETRESUID,
		unix.SYS_SETGID, unix.SYS_SETREGID, unix.SYS_SETRESGID, unix.SYS_SETFSUID, unix.SYS_SETFSGID,
		unix.SYS_SETGROUPS, unix.SYS_SETSID, unix.SYS_SETPGID,
		unix.SYS_IO_URING_SETUP, unix.SYS_IO_URING_ENTER, unix.SYS_IO_URING_REGISTER,
	}
	if runtime.GOARCH == "amd64" {
		// x86-only I/O privilege syscalls (iopl=172, ioperm=173).
		blocked = append(blocked, 172, 173)
	}
	if !network {
		blocked = append(blocked, unix.SYS_SOCKET, unix.SYS_SOCKETPAIR, unix.SYS_CONNECT, unix.SYS_BIND,
			unix.SYS_LISTEN, unix.SYS_ACCEPT, unix.SYS_ACCEPT4, unix.SYS_SENDTO, unix.SYS_RECVFROM,
			unix.SYS_SENDMSG, unix.SYS_RECVMSG)
	}
	filters := []unix.SockFilter{
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 4},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jt: 1, Jf: 0, K: linuxAuditArch()},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_KILL_PROCESS},
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 0},
	}
	for _, syscallNumber := range blocked {
		filters = append(filters,
			unix.SockFilter{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jt: 0, Jf: 1, K: syscallNumber},
			unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)},
		)
	}
	filters = append(filters, unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW})
	program := unix.SockFprog{Len: uint16(len(filters)), Filter: &filters[0]}
	if err := unix.Prctl(unix.PR_SET_SECCOMP, unix.SECCOMP_MODE_FILTER, uintptr(unsafe.Pointer(&program)), 0, 0); err != nil {
		return fmt.Errorf("attach seccomp filter: %w", err)
	}
	runtime.KeepAlive(filters)
	runtime.KeepAlive(program)
	return nil
}

func linuxAuditArch() uint32 {
	if runtime.GOARCH == "arm64" {
		return 0xc00000b7
	}
	return 0xc000003e
}
