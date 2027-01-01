//go:build windows

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"golang.org/x/sys/windows"
)

func runPlatform(ctx context.Context, request publictool.CommandRequest, _ io.Writer) (runErr error) {
	access := publictool.PathReadWrite
	if request.Sandbox.ReadOnlyWorkspace {
		return errors.New("AppContainer cannot enforce a read-only workspace")
	}
	if request.Sandbox.AdvisoryReadOnly {
		if request.Sandbox.PermissionMode != "workspace" || request.Sandbox.Network || request.Background || len(request.Sandbox.Grants) != 0 {
			return errors.New("invalid advisory read-only command policy")
		}
		// Existing ACLs may already grant rights. Never add workspace write
		// rights for an advisory command, including on protected subtrees.
		access = publictool.PathRead
	}
	workspace, err := filepath.EvalSymlinks(request.Workspace)
	if err != nil {
		return fmt.Errorf("resolve sandbox workspace: %w", err)
	}
	workspace, err = filepath.Abs(workspace)
	if err != nil {
		return err
	}
	tempDir, err := filepath.EvalSymlinks(request.Sandbox.TempDir)
	if err != nil {
		return fmt.Errorf("resolve sandbox temporary directory: %w", err)
	}
	command := filepath.Join(os.Getenv("SystemRoot"), "System32", "WindowsPowerShell", "v1.0", CommandShell())
	if _, err := os.Stat(command); err != nil {
		return fmt.Errorf("PowerShell is unavailable: %w", err)
	}
	script := "try { Set-Location -LiteralPath '" + strings.ReplaceAll(workspace, "'", "''") + "' -ErrorAction Stop; [System.Environment]::CurrentDirectory = '" + strings.ReplaceAll(workspace, "'", "''") + "' } catch { [Console]::Error.WriteLine($_.ToString()); exit 1 }; " + request.Command
	args := []string{command, "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", script}
	if request.Sandbox.PermissionMode == "full-access" {
		if !request.Sandbox.Network {
			return errors.New("full-access sandbox requires network permission on Windows")
		}
		homeDir := request.Sandbox.HomeDir
		if homeDir == "" {
			homeDir = os.Getenv("USERPROFILE")
		}
		if homeDir == "" {
			return errors.New("current-user profile is unavailable for full-access sandbox")
		}
		envOverrides := map[string]string{"TEMP": tempDir, "TMP": tempDir, "HOME": homeDir}
		return runCurrentUserProcess(ctx, args, workspace, envOverrides)
	}
	if request.Sandbox.PermissionMode != "workspace" {
		return fmt.Errorf("unsupported sandbox permission mode %q", request.Sandbox.PermissionMode)
	}

	profileName := windowsProfileName(workspace, tempDir)
	containerSID, err := createAppContainerProfile(profileName)
	if err != nil {
		return err
	}
	defer func() {
		if deleteErr := deleteAppContainerProfile(profileName); deleteErr != nil {
			runErr = errors.Join(runErr, deleteErr)
		}
	}()
	defer windows.FreeSid(containerSID)
	if restoreWinStation, winErr := grantWindowStationAndDesktop(containerSID); winErr == nil && restoreWinStation != nil {
		defer restoreWinStation()
	}

	var revert []func() error
	defer func() {
		for index := len(revert) - 1; index >= 0; index-- {
			if restoreErr := revert[index](); restoreErr != nil {
				runErr = errors.Join(runErr, fmt.Errorf("restore AppContainer ACL: %w", restoreErr))
			}
		}
	}()
	// Toolchain directories are also listed as read grants by the host.
	// Installing the same inheritable ACE twice walks the entire tree twice.
	granted := map[publictool.PathGrant]bool{}
	grant := func(path string, access publictool.PathAccess, required bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		resolved, resolveErr := filepath.EvalSymlinks(path)
		if resolveErr != nil {
			if !required && errors.Is(resolveErr, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("resolve AppContainer path %q: %w", path, resolveErr)
		}
		key := publictool.PathGrant{Path: resolved, Access: access}
		if granted[key] {
			return nil
		}
		readWrite := access == publictool.PathReadWrite
		restore, grantErr := grantAppContainerPath(resolved, containerSID, readWrite)
		if grantErr != nil {
			isAccessDenied := errors.Is(grantErr, windows.ERROR_ACCESS_DENIED) || errors.Is(grantErr, syscall.Errno(5)) || strings.Contains(grantErr.Error(), "Access is denied")
			if !required && isAccessDenied {
				return nil
			}
			if !readWrite && isAccessDenied {
				if _, readTestErr := os.Stat(resolved); readTestErr == nil {
					return nil
				}
			}
			return grantErr
		}
		granted[key] = true
		revert = append(revert, restore)
		return nil
	}
	if err := grant(workspace, access, true); err != nil {
		return err
	}
	if err := grant(tempDir, publictool.PathReadWrite, true); err != nil {
		return err
	}
	for _, path := range request.Sandbox.Grants {
		if err := grant(path.Path, path.Access, true); err != nil {
			return err
		}
	}
	for _, path := range request.Sandbox.CommandToolchainPaths {
		if err := grant(path, publictool.PathRead, false); err != nil {
			return err
		}
	}
	// A workspace-rooted provider drive avoids PowerShell inspecting private
	// ancestors merely to resolve a location. Native programs use the real cwd.
	escapedWorkspace := strings.ReplaceAll(workspace, "'", "''")
	// This process cannot use PowerShell's user module-analysis cache.
	// Load cmdlets used by the shell and redirection from trusted system modules.
	args[len(args)-1] = "try { Import-Module ($PSHOME + '\\Modules\\Microsoft.PowerShell.Utility\\Microsoft.PowerShell.Utility.psd1') -ErrorAction Stop; Import-Module ($PSHOME + '\\Modules\\Microsoft.PowerShell.Management\\Microsoft.PowerShell.Management.psd1') -ErrorAction Stop; Microsoft.PowerShell.Management\\New-PSDrive -Name LuneWorkspace -PSProvider FileSystem -Root '" + escapedWorkspace + "' -ErrorAction Stop | Out-Null; Microsoft.PowerShell.Management\\Set-Location -LiteralPath 'LuneWorkspace:\\' -ErrorAction Stop; [System.Environment]::CurrentDirectory = '" + escapedWorkspace + "' } catch { [Console]::Error.WriteLine($_.ToString()); exit 1 }; " + request.Command
	return runAppContainerProcess(ctx, containerSID, args, workspace, tempDir, request.Sandbox.Network, request.Sandbox.CommandToolchainPaths)
}

func platformDiagnostics() DiagnosticsInfo {
	return DiagnosticsInfo{Backend: "appcontainer"}
}

func runChild(publictool.CommandRequest, bool, bool) error {
	return errors.New("sandbox child mode is supported only on Linux")
}
