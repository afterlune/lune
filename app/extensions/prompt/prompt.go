// Package prompt supplies stable task boundaries and current environment facts.
package prompt

import (
	"context"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/afterlune/lune/app/internal/host/ext"
	"github.com/afterlune/lune/app/internal/host/permissions"
	"github.com/afterlune/lune/app/tools"
)

const TaskScope = "Follow the latest user direction. Keep earlier constraints unless superseded. Your plans and suggestions do not authorize further actions. Only the latest host-provided [Runtime context] applies."

// Contributor describes the active permission profile without changing the
// system prompt or tool declarations when permissions change.
type Contributor struct {
	Tools            *tools.Toolset
	Permissions      permissions.Provider
	BuiltinCommand   bool
	AdvisoryReadOnly bool
}

func (Contributor) Name() string { return "lune.prompt" }

func (c Contributor) ContributeContext(_ context.Context, req ext.ContextRequest) (ext.ContextContribution, error) {
	command := c.BuiltinCommand && slices.Contains(req.VisibleTools, "command")
	section := c.permissionContext(req, command)
	if c.Tools != nil {
		env := c.Tools.Environment(req.ExecutionID, req.PermissionMode, command)
		section = strings.TrimSpace(environmentContext(env, time.Now()) + "\n\n" + section)
	}
	return ext.ContextContribution{SystemPromptSection: TaskScope, RuntimeSection: section}, nil
}

func (c Contributor) permissionContext(req ext.ContextRequest, command bool) string {
	if req.PermissionMode == "" {
		return ""
	}
	provider := c.Permissions
	if provider == nil {
		provider = permissions.Default{}
	}
	mode, ok := provider.Resolve(req.PermissionMode)
	if !ok {
		return "Execution permissions: " + req.PermissionMode
	}
	text := "Execution permissions: " + mode.Name
	builtin := permissions.IsDefault(provider)
	if !builtin {
		if mode.Description != "" {
			text += "\n" + mode.Description
		}
	} else {
		switch mode.Name {
		case "workspace":
			text += ". Workspace edits are allowed. External edits require approval."
		case "full-access":
			text += ". Current-user access including networking."
		}
	}
	if !mode.WriteWorkspace {
		text += "\nInspect only. Do not modify files, start background processes or use the network."
	}
	if !command {
		return text
	}
	if !mode.WriteWorkspace && c.AdvisoryReadOnly {
		return text + " The sandbox cannot enforce read-only access. Commands require approval and must remain inspection-only after approval."
	}
	if builtin && mode.Name == "workspace" {
		text += " Commands run offline by default. Network access requires sandbox_permissions=network and a justification."
	}
	return text
}

func environmentContext(env tools.Environment, now time.Time) string {
	text := "Date: " + now.Format("2006-01-02 (UTC-07:00)")
	if env.Workspace != "" {
		text += "\nWorkspace: " + strconv.Quote(env.Workspace)
		text += "\nHost platform: " + runtime.GOOS + "/" + runtime.GOARCH
	}
	if env.Shell != "" {
		text += "\n\nCommand environment:\n  Shell: " + strconv.Quote(env.Shell)
		if env.FreshShellInWorkspace && env.Workspace != "" {
			text += "\n  Initial working directory: workspace root\n  Each invocation starts a new shell."
		}
		if env.Found != "" {
			text += "\n  PATH matches: " + env.Found
		}
		if env.Missing != "" {
			text += "\n  No PATH match: " + env.Missing
		}
	}
	return text
}
