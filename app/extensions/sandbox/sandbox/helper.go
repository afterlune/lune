package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"

	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

// ExitError preserves the shell's exit code across the helper boundary.
type ExitError struct{ Code int }

func (e *ExitError) Error() string { return fmt.Sprintf("sandbox command exited with code %d", e.Code) }

const HelperProtocolVersion = 2

// HelperRequest fails closed with old helpers that reject unknown JSON fields.
type HelperRequest struct {
	ProtocolVersion int  `json:"helper_protocol_version"`
	NetNSIsolated   bool `json:"net_ns_isolated,omitempty"`
	MountNSActive   bool `json:"mount_ns_active,omitempty"`
	publictool.CommandRequest
}

// DiagnosticsInfo describes the active OS sandbox backend and any fallback state.
type DiagnosticsInfo struct {
	Backend                string `json:"backend"`
	BwrapAvailable         bool   `json:"bwrap_available,omitempty"`
	BwrapPath              string `json:"bwrap_path,omitempty"`
	BwrapUnavailableReason string `json:"bwrap_unavailable_reason,omitempty"`
	SubpathReadOnlySupport bool   `json:"subpath_read_only_support,omitempty"`
}

// Diagnostics returns runtime capability information for the current OS sandbox.
func Diagnostics() DiagnosticsInfo {
	return platformDiagnostics()
}

// Run executes a serialized command request in a platform sandbox. Linux uses
// a restricted process-group child; Windows creates an AppContainer or
// restricted-token child.
func Run(request publictool.CommandRequest, output io.Writer) error {
	return RunContext(context.Background(), request, output)
}

// RunContext runs a command and releases any temporary sandbox grants if the
// caller cancels the operation.
func RunContext(ctx context.Context, request publictool.CommandRequest, output io.Writer) error {
	if ctx == nil {
		return errors.New("sandbox context is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if request.Command == "" || request.Workspace == "" {
		return errors.New("command and workspace are required")
	}
	if output == nil {
		return errors.New("command output writer is required")
	}
	if request.Sandbox.MinimalRuntime && !Diagnostics().BwrapAvailable {
		return errors.New("minimal runtime requires Linux bubblewrap")
	}
	return runPlatform(ctx, request, output)
}

// RunChild is the internal exec mode used by the Linux supervisor after it has
// established the process group. Successful execution replaces the process.
func RunChild(request publictool.CommandRequest) error {
	return RunChildWithOptions(request, false, false)
}

// RunChildWithOptions runs the sandboxed child process, preserving outer
// network- and mount-namespace isolation state when invoked under Bubblewrap.
func RunChildWithOptions(request publictool.CommandRequest, netNSIsolated, mountNSActive bool) error {
	if request.Command == "" || request.Workspace == "" {
		return errors.New("sandbox child command and workspace are required")
	}
	if request.Sandbox.MinimalRuntime && (!netNSIsolated || !mountNSActive) {
		return errors.New("minimal runtime requires isolated mounts and network")
	}
	return runChild(request, netNSIsolated, mountNSActive)
}
