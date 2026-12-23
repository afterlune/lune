package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/afterlune/lune/app/internal/terminaltext"

	core "github.com/afterlune/lune/app/internal/host"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func resolveCLIApproval(ctx context.Context, runtime cliRuntime, request core.ApprovalRequest, workspace string, keys <-chan cliInputEvent, stderr io.Writer) error {
	if _, err := fmt.Fprintln(stderr, formatCLIToolApproval(request, workspace)); err != nil {
		return err
	}
	return resolveCLIApprovalKeys(ctx, runtime, request, workspace, keys, stderr)
}

func resolveCLIApprovalKeys(ctx context.Context, runtime cliRuntime, request core.ApprovalRequest, workspace string, keys <-chan cliInputEvent, stderr io.Writer) error {
	for {
		var key cliInputEvent
		var ok bool
		select {
		case <-ctx.Done():
			return ctx.Err()
		case key, ok = <-keys:
			if !ok {
				goto unavailable
			}
		}
		handled, err := handleCLIApprovalKey(ctx, runtime, request, workspace, key, stderr)
		if err != nil {
			return err
		}
		if handled {
			return nil
		}
	}
unavailable:
	err := runtime.ResolveApprovalDecision(ctx, request.ID, publictool.ApprovalDeny)
	if err == nil {
		fmt.Fprintf(stderr, "Denied %s because interactive keyboard input became unavailable.\n", cliApprovalSummary(request, workspace))
	} else {
		fmt.Fprintf(stderr, "error: resolve approval: %v\n", err)
	}
	return err
}

func handleCLIApprovalKey(ctx context.Context, runtime cliRuntime, request core.ApprovalRequest, workspace string, key cliInputEvent, stderr io.Writer) (bool, error) {
	if key.err != nil {
		err := runtime.ResolveApprovalDecision(ctx, request.ID, publictool.ApprovalDeny)
		if err == nil {
			fmt.Fprintf(stderr, "Denied %s because interactive keyboard input is unavailable.\n", cliApprovalSummary(request, workspace))
		} else {
			fmt.Fprintf(stderr, "error: resolve approval: %v\n", err)
		}
		return true, err
	}
	if key.escape {
		return false, errors.New("approval interrupted")
	}
	var decision publictool.ApprovalDecision
	var decisionText string
	switch unicode.ToLower(key.rune) {
	case '1', 'y':
		decision = publictool.ApprovalAllowOnce
		decisionText = "Approved this tool call once."
		if request.PathGrant != nil {
			decisionText = "Allowed this call once; the directory is not remembered for the session."
		}
	case '2', 's':
		if request.RequireExplicitConfirmation {
			return false, nil
		}
		decision = publictool.ApprovalAllowSession
		if request.PathGrant != nil {
			decisionText = "Granted directory access for this session."
		} else {
			decisionText = "Approved for this session."
		}
	case '3', 'n':
		decision = publictool.ApprovalDeny
		decisionText = "Denied this tool call."
	default:
		return false, nil
	}
	if err := runtime.ResolveApprovalDecision(ctx, request.ID, decision); err != nil {
		fmt.Fprintf(stderr, "error: resolve approval: %v\n", err)
		return true, fmt.Errorf("resolve approval: %w", err)
	}
	_, _ = fmt.Fprintln(stderr, decisionText)
	return true, nil
}

func formatCLIToolApproval(request core.ApprovalRequest, workspace string) string {
	reviewReason := ""
	if request.Reason != "" {
		reviewReason = "\nReason: " + cleanCLIInlineText(request.Reason)
	}
	if request.PathGrant != nil {
		access := "read-only"
		if request.PathGrant.Access == publictool.PathReadWrite {
			access = "read and write"
		}
		if request.RequireExplicitConfirmation {
			return fmt.Sprintf("Confirm irreversible operation with %s access to %s?%s\nPress 1/Y to allow once, 3/N to deny, or Esc to interrupt the task.",
				access, cleanCLIInlineText(request.PathGrant.Path), reviewReason)
		}
		return fmt.Sprintf("Grant %s access to %s and its subdirectories?%s\nPress 1/Y to allow this call once, 2/S to grant for this session, 3/N to deny, or Esc to interrupt the task.",
			access, cleanCLIInlineText(request.PathGrant.Path), reviewReason)
	}
	details := ""
	warning := ""
	if request.Tool == "command" {
		var args map[string]json.RawMessage
		_ = json.Unmarshal(request.Arguments, &args)
		var command string
		_ = json.Unmarshal(args["command"], &command)
		details = "\nCommand: " + cleanCLIInlineText(command)
		var permission, why string
		_ = json.Unmarshal(args["sandbox_permissions"], &permission)
		_ = json.Unmarshal(args["justification"], &why)
		if permission == "network" {
			details = "\nNetwork access requested" + details
		}
		if why != "" {
			warning = "\nReason: " + cleanCLIInlineText(why)
		}
		for _, key := range []string{"command", "justification", "sandbox_permissions"} {
			delete(args, key)
		}
		if len(args) > 0 {
			data, _ := json.Marshal(args)
			details += "\n" + cleanCLIInlineText(string(data))
		}
	}
	if request.Tool == "command" && !request.RequireExplicitConfirmation {
		return strings.TrimSpace(details+warning+reviewReason) + "\n1/Y Allow once · 2/S Allow same action this session · 3/N Deny · Esc Interrupt"
	}
	if request.RequireExplicitConfirmation && request.Tool == "subagent" {
		return fmt.Sprintf("Confirm cross-service delegation?%s\n%s\nPress 1/Y to allow once, 3/N to deny, or Esc to interrupt the task.", reviewReason, cleanCLIInlineText(string(request.Arguments)))
	}
	if request.RequireExplicitConfirmation {
		return fmt.Sprintf("Confirm irreversible destructive operation: %s?%s%s%s\nPress 1/Y to allow once, 3/N to deny, or Esc to interrupt the task.",
			cliApprovalSummary(request, workspace), reviewReason, details, warning)
	}
	return fmt.Sprintf("Allow %s?%s%s%s\nPress 1/Y to approve once, 2/S to allow the same action this session, 3/N to deny, or Esc to interrupt the task.",
		cliApprovalSummary(request, workspace), reviewReason, details, warning)
}

func cliApprovalSummary(request core.ApprovalRequest, workspace string) string {
	var args map[string]json.RawMessage
	_ = json.Unmarshal(request.Arguments, &args)
	var pathValue, rawURL string
	_ = json.Unmarshal(args["path"], &pathValue)
	_ = json.Unmarshal(args["url"], &rawURL)
	path := cliApprovalPath(pathValue, workspace)
	summary := "Working on a tool request"
	switch request.Tool {
	case "read_file":
		summary = cliApprovalPathSummary("Reading", path)
	case "write_file":
		summary = cliApprovalPathSummary("Writing", path)
	case "edit_file":
		summary = cliApprovalPathSummary("Editing", path)
	case "glob":
		var pattern *string
		if json.Unmarshal(args["pattern"], &pattern) == nil && pattern != nil {
			summary = "Finding project files"
		} else {
			summary = cliApprovalPathSummary("Listing", path)
		}
	case "grep":
		if path == "" {
			summary = "Searching project files"
		} else {
			summary = "Searching " + path
		}
	case "web_search":
		summary = "Searching the web"
	case "web_fetch":
		if parsed, err := url.Parse(rawURL); err == nil && parsed.Hostname() != "" {
			summary = "Fetching " + parsed.Hostname()
		} else {
			summary = "Fetching a web page"
		}
	case "command":
		summary = "Running a shell command"
	default:
		if request.Tool != "" {
			summary = "Tool " + request.Tool
		}
	}
	// Tool arguments and extension tool names may originate from model output.
	// Keep their display on one terminal line and prevent ANSI control sequences.
	return cleanCLIInlineText(summary)
}

func cliApprovalPath(value, workspace string) string {
	value = strings.TrimSpace(value)
	if value == "" || filepath.IsAbs(value) {
		return ""
	}
	clean := filepath.Clean(filepath.FromSlash(value))
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return ""
	}
	if workspace == "" {
		return filepath.ToSlash(clean)
	}
	absolute := filepath.Clean(filepath.Join(workspace, clean))
	relative, err := filepath.Rel(workspace, absolute)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return filepath.ToSlash(clean)
	}
	return filepath.ToSlash(absolute)
}

func cliApprovalPathSummary(action, path string) string {
	if path == "" {
		return action + " a workspace file"
	}
	return action + " " + path
}

func cleanCLIInlineText(value string) string {
	value = strings.ReplaceAll(value, "\r\n", "\\r\\n")
	value = strings.ReplaceAll(value, "\n", "\\n")
	value = strings.ReplaceAll(value, "\r", "\\r")
	value = strings.ReplaceAll(value, "\t", "\\t")
	return terminaltext.Sanitize(value)
}
