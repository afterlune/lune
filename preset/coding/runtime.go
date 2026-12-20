// Package coding composes the Lune microkernel with externalized coding
// extensions (currently MCP, with coding tools, workflow, and team composed
// here as they move out of core).
package coding

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"sync"

	"github.com/afterlune/lune/core"
	"github.com/afterlune/lune/core/model"
	"github.com/afterlune/lune/core/tool"
	"github.com/afterlune/lune/ext/mcp"
)

// Config configures a coding Runtime.
type Config struct {
	core.Config
	// MCPServers overrides ProjectConfig.MCPServers when non-nil.
	MCPServers map[string]mcp.ServerConfig
	// Memory controls the default engram MCP server.
	Memory mcp.MemoryConfig
	// RestoreEnabledMCP restores and persists enabled MCP servers across restarts.
	RestoreEnabledMCP bool
	// BrowserOpener customizes how authorization URLs are presented.
	BrowserOpener mcp.BrowserOpener
	// CredentialStorage customizes where OAuth credentials are stored.
	CredentialStorage mcp.CredentialStorage
}

// Runtime embeds *core.Core and owns the externalized MCP manager lifecycle.
type Runtime struct {
	*core.Core
	MCP *mcp.Manager

	mcpExt         *mcp.Extension
	memoryDisabled bool
	mu             sync.Mutex
	mcpServers     map[string]mcp.ServerConfig
}

// New constructs a Core runtime wired with the MCP extension.
//
// Any storage extension supplied in cfg.Extensions stays ahead of the MCP
// extension so Core's LIFO close shuts down MCP before storage and locks.
func New(cfg Config) (*Runtime, error) {
	var rawServers map[string]mcp.ServerConfig
	if cfg.MCPServers != nil {
		rawServers = mcp.CloneServers(cfg.MCPServers)
	} else if cfg.ProjectConfig != nil {
		rawServers = convertMCPServers(cfg.ProjectConfig.MCPServers)
	}
	resolvedServers := mcp.ResolveServers(rawServers, cfg.Memory.Disabled)

	mcpExt := mcp.NewExtension(nil)
	coreCfg := cfg.Config
	coreCfg.Extensions = append(slices.Clone(cfg.Extensions), mcpExt)

	c, err := core.New(coreCfg)
	if err != nil {
		return nil, err
	}

	mcpWorkspace := c.Workspace()
	if mcpWorkspace == "" {
		mcpWorkspace = coreCfg.StateDir
		if mcpWorkspace == "" {
			mcpWorkspace = os.TempDir()
		}
	}
	mcpStateDir := coreCfg.StateDir
	if mcpStateDir == "" {
		mcpStateDir = os.TempDir()
	}

	limits := mcpLimitsFromAttachments(c.ProjectAttachmentLimits())
	mgr, err := mcp.NewManager(mcp.Options{
		Workspace:      mcpWorkspace,
		StateDir:       mcpStateDir,
		Servers:        resolvedServers,
		Limits:         limits,
		RestoreEnabled: cfg.RestoreEnabledMCP,
		Logger:         coreCfg.Logger,
		Browser:        cfg.BrowserOpener,
		Credentials:    cfg.CredentialStorage,
		ReplaceTools:   c.ReplaceToolGroup,
		ReplaceToolOverrides: func(_, source string, registrations []tool.Registration) error {
			return c.ReplaceToolGroupWithOverrides(source, registrations)
		},
		OnOverrideChange:   mcpExt.EmitOverrideChange,
		RequestInteraction: c.RequestToolInteraction,
	})
	if err != nil {
		_ = c.Close(context.Background())
		return nil, err
	}
	mcpExt.SetManager(mgr)
	if cfg.RestoreEnabledMCP {
		for _, restoreErr := range mgr.RestoreEnabled() {
			if coreCfg.Logger != nil {
				coreCfg.Logger.Warn("could not restore enabled MCP server", "error_type", fmt.Sprintf("%T", restoreErr))
			}
		}
	}

	return &Runtime{
		Core:           c,
		MCP:            mgr,
		mcpExt:         mcpExt,
		memoryDisabled: cfg.Memory.Disabled,
		mcpServers:     mcp.CloneServers(resolvedServers),
	}, nil
}

// MCPServers returns the status of every configured MCP server.
func (r *Runtime) MCPServers() []mcp.ServerStatus {
	if r == nil || r.MCP == nil {
		return nil
	}
	return r.MCP.List()
}

// EnableMCPServer connects and enables a configured MCP server when no task is running.
func (r *Runtime) EnableMCPServer(name string) error {
	if r == nil || r.MCP == nil {
		return errors.New("MCP manager is unavailable")
	}
	return r.Core.WithIdleRuntimeConfigLock("change MCP servers", func() error {
		return r.MCP.Enable(name)
	})
}

// DisableMCPServer disconnects and disables an MCP server when no task is running.
func (r *Runtime) DisableMCPServer(name string) error {
	if r == nil || r.MCP == nil {
		return errors.New("MCP manager is unavailable")
	}
	return r.Core.WithIdleRuntimeConfigLock("change MCP servers", func() error {
		return r.MCP.Disable(name)
	})
}

// AuthenticateMCPServer runs interactive OAuth authorization for an MCP server when idle.
func (r *Runtime) AuthenticateMCPServer(ctx context.Context, name string) error {
	if r == nil || r.MCP == nil {
		return errors.New("MCP manager is unavailable")
	}
	return r.Core.WithIdleRuntimeConfigLock("authorize an MCP server", func() error {
		return r.MCP.Authorize(ctx, name)
	})
}

// OpenMCPURL opens an MCP elicitation URL through the configured browser opener.
func (r *Runtime) OpenMCPURL(serverName, target string) error {
	if r == nil || r.MCP == nil {
		return errors.New("MCP manager is unavailable")
	}
	return r.MCP.OpenElicitationURL(serverName, target)
}

// ReloadProjectConfig reloads Core configuration and applies MCP server/limit changes.
func (r *Runtime) ReloadProjectConfig(ctx context.Context, project core.ProjectConfig, personalInstructions string) (core.ConfigReloadResult, error) {
	if r == nil || r.Core == nil {
		return core.ConfigReloadResult{}, errors.New("runtime is unavailable")
	}
	res, err := r.Core.ReloadProjectConfig(ctx, project, personalInstructions)
	if err != nil {
		return res, err
	}
	if r.MCP == nil {
		return res, nil
	}
	nextMCP := mcp.ResolveServers(convertMCPServers(project.MCPServers), r.memoryDisabled)
	limits := mcpLimitsFromAttachments(r.Core.ProjectAttachmentLimits())

	r.mu.Lock()
	mcpChanged := !mcpServerMapsEqual(r.mcpServers, nextMCP)
	r.mu.Unlock()

	appliedMCP := false
	if mcpChanged {
		lockErr := r.Core.WithIdleRuntimeConfigLock("update MCP servers", func() error {
			for _, mcpErr := range r.MCP.UpdateServers(nextMCP, limits) {
				if mcpErr != nil {
					res.MCPWarnings = append(res.MCPWarnings, mcpErr.Error())
				}
			}
			r.mu.Lock()
			r.mcpServers = mcp.CloneServers(nextMCP)
			r.mu.Unlock()
			appliedMCP = true
			return nil
		})
		res.MCPPending = lockErr != nil || !appliedMCP
	}
	if !appliedMCP {
		r.MCP.SetLimits(limits)
	}
	return res, nil
}

// ListMCPPrompts lists prompts from an enabled MCP server scoped to sr.
func (r *Runtime) ListMCPPrompts(ctx context.Context, sr *core.SessionRuntime, serverName string) ([]mcp.Prompt, error) {
	hostCtx, err := r.mcpHostContext(ctx, sr)
	if err != nil {
		return nil, err
	}
	return r.MCP.ListPrompts(hostCtx, serverName)
}

// GetMCPPrompt retrieves a prompt from an enabled MCP server scoped to sr.
func (r *Runtime) GetMCPPrompt(ctx context.Context, sr *core.SessionRuntime, serverName, promptName string, arguments map[string]string) (mcp.PromptResult, error) {
	hostCtx, err := r.mcpHostContext(ctx, sr)
	if err != nil {
		return mcp.PromptResult{}, err
	}
	return r.MCP.GetPrompt(hostCtx, serverName, promptName, arguments)
}

// ListMCPResources lists resource metadata from an enabled MCP server scoped to sr.
func (r *Runtime) ListMCPResources(ctx context.Context, sr *core.SessionRuntime, serverName string) ([]mcp.Resource, error) {
	hostCtx, err := r.mcpHostContext(ctx, sr)
	if err != nil {
		return nil, err
	}
	return r.MCP.ListResources(hostCtx, serverName)
}

// ListMCPResourceTemplates lists resource templates from an enabled MCP server scoped to sr.
func (r *Runtime) ListMCPResourceTemplates(ctx context.Context, sr *core.SessionRuntime, serverName string) ([]mcp.ResourceTemplate, error) {
	hostCtx, err := r.mcpHostContext(ctx, sr)
	if err != nil {
		return nil, err
	}
	return r.MCP.ListResourceTemplates(hostCtx, serverName)
}

// ReadMCPResource reads a resource from an enabled MCP server scoped to sr.
func (r *Runtime) ReadMCPResource(ctx context.Context, sr *core.SessionRuntime, serverName, uri string) (*model.ResponseInput, error) {
	hostCtx, err := r.mcpHostContext(ctx, sr)
	if err != nil {
		return nil, err
	}
	return r.MCP.ReadResource(hostCtx, serverName, uri)
}

func (r *Runtime) mcpHostContext(ctx context.Context, sr *core.SessionRuntime) (context.Context, error) {
	if r == nil || r.MCP == nil {
		return nil, errors.New("MCP manager is unavailable")
	}
	if sr == nil {
		return nil, errors.New("session runtime is required")
	}
	return sr.HostToolContext(ctx)
}

func convertMCPServers(servers map[string]core.MCPServerConfig) map[string]mcp.ServerConfig {
	if len(servers) == 0 {
		return nil
	}
	out := make(map[string]mcp.ServerConfig, len(servers))
	for name, s := range servers {
		out[name] = mcp.ServerConfig{
			Transport:         mcp.Transport(s.Transport),
			Command:           s.Command,
			Args:              slices.Clone(s.Args),
			Env:               maps.Clone(s.Env),
			InheritEnv:        slices.Clone(s.InheritEnv),
			URL:               s.URL,
			ClientMetadataURL: s.ClientMetadataURL,
			ToolOverrides:     maps.Clone(s.ToolOverrides),
		}
	}
	return out
}

func mcpLimitsFromAttachments(attachments core.AttachmentLimits) mcp.Limits {
	return mcp.Limits{
		MaxBinaryBlocks: attachments.MaxFiles,
		MaxFileBytes:    attachments.MaxFileBytes,
		MaxTotalBytes:   attachments.MaxTotalBytes,
	}
}

func mcpServerMapsEqual(a, b map[string]mcp.ServerConfig) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	return reflect.DeepEqual(a, b)
}
