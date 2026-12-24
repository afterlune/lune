//go:build darwin

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

const seatbeltExecutable = "/usr/bin/sandbox-exec"

func runPlatform(ctx context.Context, request publictool.CommandRequest, output io.Writer) error {
	paths, err := resolveSandboxPaths(request)
	if err != nil {
		return err
	}
	profile, err := buildSeatbeltProfile(request.Sandbox, paths)
	if err != nil {
		return err
	}

	command := exec.CommandContext(ctx, seatbeltExecutable, "-p", profile, CommandShell(), "-c", request.Command)
	command.Dir = paths.Workspace
	command.Env = sandboxEnvironment(paths.TempDir, paths.CacheDir, paths.HomeDir, request.Sandbox.CommandToolchainPaths)
	command.Stdout, command.Stderr = output, output
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = func() error {
		if command.Process == nil {
			return os.ErrProcessDone
		}
		return killProcessGroup(command.Process.Pid)
	}
	command.WaitDelay = time.Second

	if err := command.Start(); err != nil {
		return fmt.Errorf("start macOS sandbox command: %w", err)
	}
	err = command.Wait()
	// Terminate any background processes remaining in the child process group.
	_ = killProcessGroup(command.Process.Pid)
	if err != nil {
		if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
			if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
				return fmt.Errorf("sandboxed command killed by signal %v: %w", status.Signal(), &ExitError{Code: exit.ExitCode()})
			}
			return &ExitError{Code: exit.ExitCode()}
		}
		return err
	}
	return nil
}

func platformDiagnostics() DiagnosticsInfo {
	return DiagnosticsInfo{Backend: "seatbelt", SubpathReadOnlySupport: true}
}

func runChild(publictool.CommandRequest, bool, bool) error {
	return errors.New("sandbox child mode is supported only on Linux")
}

func buildSeatbeltProfile(policy publictool.SandboxPolicy, paths resolvedSandboxPaths) (string, error) {
	if err := validateReadOnlySandboxPolicy(policy); err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("(version 1)\n")

	if policy.PermissionMode == "full-access" {
		b.WriteString("(allow default)\n")
		for _, grant := range policy.Grants {
			if _, err := filepath.EvalSymlinks(grant.Path); err != nil {
				return "", fmt.Errorf("resolve granted path %q: %w", grant.Path, err)
			}
			if grant.Access != publictool.PathRead && grant.Access != publictool.PathReadWrite {
				return "", fmt.Errorf("unsupported path grant access %q", grant.Access)
			}
		}
		if !policy.Network {
			b.WriteString("(deny network*)\n")
		}
		if err := appendSeatbeltProtectedReadOnly(&b, policy.ProtectedPaths); err != nil {
			return "", err
		}
		return b.String(), nil
	}

	if policy.PermissionMode != "workspace" {
		return "", fmt.Errorf("unsupported sandbox permission mode %q", policy.PermissionMode)
	}

	b.WriteString("(deny default)\n")
	b.WriteString("(allow process-exec)\n")
	b.WriteString("(allow process-fork)\n")
	b.WriteString("(allow signal (target same-sandbox))\n")
	b.WriteString("(allow process-info* (target same-sandbox))\n")
	b.WriteString("(allow sysctl-read)\n")
	b.WriteString("(allow mach-lookup)\n")
	b.WriteString("(allow file-read-metadata)\n")
	b.WriteString("(allow file-ioctl (literal \"/dev/null\") (literal \"/dev/zero\") (literal \"/dev/tty\") (literal \"/dev/dtracehelper\"))\n")
	b.WriteString("(allow file-read* file-write* (literal \"/dev/null\") (literal \"/dev/zero\") (literal \"/dev/dtracehelper\"))\n")
	b.WriteString("(allow file-read* (literal \"/\") (literal \"/dev\") (literal \"/dev/random\") (literal \"/dev/urandom\") (subpath \"/dev/fd\"))\n")

	for _, root := range darwinRuntimeReadPaths() {
		if err := writeSeatbeltPathRule(&b, "file-read* file-map-executable", root, false); err != nil {
			return "", err
		}
	}

	if policy.ReadOnlyWorkspace {
		if err := writeSeatbeltPathRule(&b, "file-read* file-map-executable", paths.Workspace, false); err != nil {
			return "", err
		}
	}

	writePaths := []string{paths.TempDir}
	if !policy.ReadOnlyWorkspace {
		writePaths = append(writePaths, paths.Workspace)
	}
	if paths.CacheDir != "" && paths.CacheDir != paths.TempDir {
		writePaths = append(writePaths, paths.CacheDir)
	}
	for _, path := range writePaths {
		if err := writeSeatbeltPathRule(&b, "file-read* file-write* file-map-executable", path, false); err != nil {
			return "", err
		}
	}

	for _, grant := range policy.Grants {
		resolved, err := filepath.EvalSymlinks(grant.Path)
		if err != nil {
			return "", fmt.Errorf("resolve granted path %q: %w", grant.Path, err)
		}
		info, err := os.Stat(resolved)
		if err != nil {
			return "", fmt.Errorf("inspect granted path %q: %w", grant.Path, err)
		}
		op := "file-read* file-map-executable"
		switch grant.Access {
		case publictool.PathRead:
		case publictool.PathReadWrite:
			op = "file-read* file-write* file-map-executable"
		default:
			return "", fmt.Errorf("unsupported path grant access %q", grant.Access)
		}
		if err := writeSeatbeltPathRule(&b, op, resolved, !info.IsDir()); err != nil {
			return "", err
		}
	}

	if policy.Network {
		b.WriteString("(allow network*)\n")
		b.WriteString("(allow system-socket)\n")
	}
	if err := appendSeatbeltProtectedReadOnly(&b, policy.ProtectedPaths); err != nil {
		return "", err
	}
	if policy.ReadOnlyWorkspace {
		if err := appendSeatbeltDeniedRead(&b, policy.DeniedReadPaths); err != nil {
			return "", err
		}
	}

	return b.String(), nil
}

func appendSeatbeltProtectedReadOnly(b *strings.Builder, protected []string) error {
	for _, path := range protected {
		resolved, info, exists, err := resolveExistingProtectedTarget(path)
		if err != nil {
			return err
		}
		if exists {
			if err := writeSeatbeltActionPathRule(b, "deny", "file-write*", resolved, !info.IsDir()); err != nil {
				return err
			}
			continue
		}
		// Seatbelt supports denying writes to future paths under an existing
		// ancestor (e.g. .git/hooks before git init).
		canon := canonicalizeSandboxPath(path)
		if canon != "" {
			if err := writeSeatbeltActionPathRule(b, "deny", "file-write*", canon, false); err != nil {
				return err
			}
		}
	}
	return nil
}

func appendSeatbeltDeniedRead(b *strings.Builder, denied []string) error {
	for _, path := range denied {
		resolved, info, exists, err := resolveExistingProtectedTarget(path)
		if err != nil {
			return err
		}
		if exists {
			if err := writeSeatbeltActionPathRule(b, "deny", "file-read*", resolved, !info.IsDir()); err != nil {
				return err
			}
			continue
		}
		canon := canonicalizeSandboxPath(path)
		if canon != "" {
			if err := writeSeatbeltActionPathRule(b, "deny", "file-read*", canon, false); err != nil {
				return err
			}
		}
	}
	return nil
}

func darwinRuntimeReadPaths() []string {
	return []string{
		"/System",
		"/Library",
		"/usr",
		"/bin",
		"/sbin",
		"/opt",
		"/private/etc",
		"/private/var/db",
		"/private/var/select",
		"/private/var/run",
	}
}

func writeSeatbeltPathRule(b *strings.Builder, operation, path string, literal bool) error {
	return writeSeatbeltActionPathRule(b, "allow", operation, path, literal)
}

func writeSeatbeltActionPathRule(b *strings.Builder, action, operation, path string, literal bool) error {
	quoted, err := quoteSBPLString(path)
	if err != nil {
		return err
	}
	matcher := "subpath"
	if literal {
		matcher = "literal"
	}
	fmt.Fprintf(b, "(%s %s (%s %s))\n", action, operation, matcher, quoted)
	if resolved, err := filepath.EvalSymlinks(path); err == nil && resolved != path {
		quotedResolved, err := quoteSBPLString(resolved)
		if err != nil {
			return err
		}
		fmt.Fprintf(b, "(%s %s (%s %s))\n", action, operation, matcher, quotedResolved)
	}
	return nil
}

func quoteSBPLString(value string) (string, error) {
	if strings.ContainsAny(value, "\x00\r\n") {
		return "", fmt.Errorf("sandbox path %q contains invalid control characters", value)
	}
	replacer := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	return `"` + replacer.Replace(value) + `"`, nil
}
