package tools

import (
	"context"

	"github.com/afterlune/lune"
	"github.com/afterlune/lune/app/extensions/sandbox/executor"
	"github.com/afterlune/lune/app/internal/host/embedded"
	"github.com/afterlune/lune/app/internal/host/model"
)

// Default opens the application toolset for lune.Config.Defaults. The caller
// closes the returned Toolset after all sessions using it have stopped.
// Set Config.Authorize to an explicit profile such as access.Workspace.Authorize.
// Commands use the companion sandbox helper. Calls requiring an interactive
// decision are denied. Use Config.Tools and Config.Disabled for overrides.
func Default(opts ToolsetOptions) (*Toolset, []lune.Tool, error) {
	if opts.CommandExecutor == nil {
		opts.CommandExecutor = executor.SandboxedCommandExecutor{HelperPath: opts.SandboxHelperPath}
	}
	set, err := NewToolset(opts)
	if err != nil {
		return nil, nil, err
	}
	defaults, err := embedded.Bind(set.Registrations(), set.PermissionPolicy(nil), model.MediaSupport{Images: opts.SupportsInputImages, Audio: opts.SupportsInputAudio, Video: opts.SupportsInputVideo})
	if err != nil {
		_ = set.Close(context.Background())
		return nil, nil, err
	}
	return set, defaults, nil
}
