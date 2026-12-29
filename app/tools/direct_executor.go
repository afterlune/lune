package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"github.com/afterlune/lune/app/internal/commandlog"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

// DirectCommandExecutor executes commands directly via the host shell without kernel sandboxing.
type DirectCommandExecutor struct{}

func directShell() (string, string) {
	if runtime.GOOS == "windows" {
		return "cmd.exe", "/c"
	}
	return "/bin/sh", "-c"
}

// StartsFreshShellInWorkspace reports that every command starts a new shell at the workspace root.
func (DirectCommandExecutor) StartsFreshShellInWorkspace() bool { return true }

// LocalCommandEnvironment reports the direct shell and its inherited search path.
func (DirectCommandExecutor) LocalCommandEnvironment(_ []string) (shell, path string) {
	shell, _ = directShell()
	return shell, os.Getenv("PATH")
}

func (DirectCommandExecutor) Execute(ctx context.Context, request publictool.CommandRequest) (publictool.CommandResult, error) {
	if ctx == nil {
		return publictool.CommandResult{}, errors.New("command context is required")
	}
	if strings.TrimSpace(request.Command) == "" || strings.TrimSpace(request.Workspace) == "" {
		return publictool.CommandResult{}, errors.New("command and workspace are required")
	}
	if request.Sandbox.ReadOnlyWorkspace {
		return publictool.CommandResult{}, errors.New("read-only shell requires an active OS sandbox; cannot fall back to direct execution")
	}

	shell, flag := directShell()
	command := exec.CommandContext(ctx, shell, flag, request.Command)
	command.Dir = request.Workspace
	configureCommandProcess(command)

	output := &commandlog.Buffer{OnOutput: request.OnOutput}
	command.Stdout, command.Stderr = output, output

	if err := command.Start(); err != nil {
		return publictool.CommandResult{}, fmt.Errorf("start command: %w", err)
	}

	err := command.Wait()
	text, truncated := output.String()

	if callbackErr := output.Err(); callbackErr != nil {
		return publictool.CommandResult{OutputTruncated: truncated, Output: text, ExitCode: commandExitCode(command)}, fmt.Errorf("capture command output: %w", callbackErr)
	}
	if ctx.Err() != nil {
		return publictool.CommandResult{OutputTruncated: truncated, Output: text}, fmt.Errorf("command stopped: %w", ctx.Err())
	}
	if err != nil {
		return publictool.CommandResult{OutputTruncated: truncated, Output: text, ExitCode: commandExitCode(command)}, fmt.Errorf("command failed: %w", err)
	}

	exitCode := 0
	return publictool.CommandResult{OutputTruncated: truncated, Output: text, ExitCode: &exitCode}, nil
}

func IsSandboxDisabled(allowLocalCommand bool) bool {
	if allowLocalCommand {
		return true
	}
	val := strings.ToLower(strings.TrimSpace(os.Getenv("LUNE_SANDBOX")))
	if val == "off" || val == "0" || val == "false" || val == "no" || val == "disable" || val == "disabled" {
		return true
	}
	noSandbox := strings.ToLower(strings.TrimSpace(os.Getenv("LUNE_NO_SANDBOX")))
	return noSandbox == "1" || noSandbox == "true" || noSandbox == "yes" || noSandbox == "on"
}

func commandExitCode(command *exec.Cmd) *int {
	if command.ProcessState == nil {
		return nil
	}
	code := command.ProcessState.ExitCode()
	return &code
}
