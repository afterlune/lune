package tui

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/afterlune/lune/app/extensions/mcp"
	"github.com/afterlune/lune/app/extensions/workflow/analysis"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/settings"
	"github.com/charmbracelet/colorprofile"
)

// MCPController exposes externalized MCP management to the TUI.
type MCPController interface {
	MCPServers() []mcp.ServerStatus
	EnableMCPServer(string) error
	DisableMCPServer(string) error
	AuthenticateMCPServer(context.Context, string) error
}

// CommandController exposes externalized background/foreground command control to the TUI.
type CommandController interface {
	analysis.Commands
	ListCommands(ctx context.Context, sessionID string) ([]core.CommandInfo, error)
	ReadCommand(ctx context.Context, sessionID, id string, opts core.CommandReadOptions) (core.CommandOutput, error)
	StopCommand(ctx context.Context, sessionID, id string) (core.CommandOutput, error)
}

// LaunchOptions configures initial TUI session settings.
type LaunchOptions struct {
	// CopyToClient forwards user-selected text to the attached terminal client.
	CopyToClient          func(string) error
	TerminalContext       context.Context
	Size                  tea.WindowSizeMsg
	Resizes               <-chan tea.WindowSizeMsg
	ColorProfile          colorprofile.Profile
	MCP                   MCPController
	Commands              CommandController
	Toolchains            settings.ToolchainController
	SpinnerVerbs          SpinnerVerbs
	ModelConnections      ModelConnections
	ModelConnectionNotice string
	SessionID             string
	ModelProfile          string
	PermissionMode        core.PermissionMode
	PlanMode              bool
	NoSandbox             bool
	Input                 io.Reader
	Output                io.Writer
}

// RunWithOptions starts the Lune Bubble Tea TUI with custom launch options.
func RunWithOptions(client *core.Core, opts LaunchOptions) error {
	ctx := context.Background()
	userSettings, settingsErr := settings.OpenUser()
	if settingsErr == nil {
		if mode, found, err := userSettings.TUITheme(); err == nil && found {
			SetThemeMode(ThemeMode(mode))
		} else {
			SetThemeMode(ThemeModeAuto)
			if err != nil {
				settingsErr = err
			}
		}
	} else {
		SetThemeMode(ThemeModeAuto)
	}
	if userSettings != nil {
		defer userSettings.Close()
	}

	var sessionID string

	if opts.SessionID != "" {
		targetID := ""
		if s, err := client.GetSession(ctx, opts.SessionID); err == nil {
			targetID = s.ID
		} else {
			sessions, err := client.ListSessions(ctx, 100, false)
			if err != nil {
				return fmt.Errorf("list sessions: %w", err)
			}
			var matches []core.Session
			for _, s := range sessions {
				if strings.HasPrefix(strings.ToLower(s.ID), strings.ToLower(opts.SessionID)) {
					matches = append(matches, s)
				}
			}
			if len(matches) == 0 {
				return fmt.Errorf("session not found: %q", opts.SessionID)
			}
			if len(matches) > 1 {
				return fmt.Errorf("session prefix %q is ambiguous (%d matches)", opts.SessionID, len(matches))
			}
			targetID = matches[0].ID
		}
		sessionID = targetID
	}

	var pendingDir string
	if client.StateDir() != "" {
		pendingDir = filepath.Join(client.StateDir(), "pending-input")
	}
	pending, recoveredID, pendingErr := recoverSubmission(ctx, client, pendingDir, sessionID)
	if pending != nil {
		defer pending.release()
		sessionID = recoveredID
	}
	// Apply the model profile now for an existing session. A draft session keeps it
	// pending so launching the TUI never persists an empty session.
	if opts.ModelProfile != "" {
		option, ok := settings.FindProfile(client.ListModelProfiles(), opts.ModelProfile)
		if !ok {
			return fmt.Errorf("unknown model profile %q", opts.ModelProfile)
		}
		opts.ModelProfile = option.Profile
		if sessionID != "" {
			if _, err := settings.ApplyModelProfile(ctx, client, sessionID, opts.ModelProfile); err != nil {
				return fmt.Errorf("set model profile: %w", err)
			}
		}
	}

	// Keep launch overrides local to the initially opened session.
	if opts.PermissionMode != "" && indexOfPermissionMode(opts.PermissionMode) < 0 {
		return fmt.Errorf("invalid permission mode %q", opts.PermissionMode)
	}

	// Open session runtime for an existing session; draft sessions open theirs when
	// the first message creates them.
	var runtime *core.SessionRuntime
	if sessionID != "" {
		opened, err := client.OpenSessionRuntime(ctx, sessionID)
		if err != nil {
			return fmt.Errorf("open session runtime: %w", err)
		}
		runtime = opened
	}

	// Initialize model
	in := opts.Input
	if in == nil {
		in = os.Stdin
	}
	out := opts.Output
	if out == nil {
		out = os.Stdout
	}
	out, terminalTitle := prepareTerminalOutput(out, opts.TerminalContext != nil)

	model := newTUIModel(client, runtime, sessionID)
	model.pendingDir = pendingDir
	model.launchLimit = opts.PermissionMode
	model.sandboxDisabled = opts.NoSandbox
	if sessionID == "" {
		model.permissionMode, model.planPermission = settings.PermissionPresets(core.SessionSettings{})
	}
	if opts.PermissionMode != "" {
		model.permissionMode = opts.PermissionMode
		model.planPermission = opts.PermissionMode
	}
	model.spinner.words = opts.SpinnerVerbs.words()
	model.mcp = opts.MCP
	model.commands = opts.Commands
	model.toolchains = opts.Toolchains
	model.terminalTitle = terminalTitle
	var terminalOutput io.Writer
	if terminalTitle != nil {
		terminalOutput = out
	}
	model.input.clipboardWriter = clipboardWriter(terminalOutput, opts.CopyToClient)
	model.modelConnections = opts.ModelConnections
	defer func() {
		if model.connectionScreen != nil {
			model.connectionScreen.cancel()
		}
	}()
	model.settingsStore = userSettings
	model.applyLastSessionDefaults()
	if opts.PlanMode {
		model.planMode = true
	}
	if sessionID == "" {
		if opts.ModelProfile != "" {
			model.orchestrator.Enabled = false
			model.setProfile(opts.ModelProfile)
		}
		model.refreshMainContextWindow()
	} else if opts.PlanMode && model.orchestrator.Enabled {
		model.refreshMainContextWindow()
	}
	if opts.ModelConnectionNotice != "" {
		model.addSystemEntry(opts.ModelConnectionNotice)
	}
	if settingsErr != nil {
		model.addSystemEntry("Could not load the saved TUI theme; using `auto`: " + settingsErr.Error())
	}

	if opts.ModelProfile != "" && sessionID != "" {
		model.currentModel = client.ModelForSession(ctx, sessionID)
	}

	defer func() {
		if model.run.runtimeCancel != nil {
			model.run.runtimeCancel()
		}
		if model.boundCancel != nil {
			model.boundCancel()
		}
		if model.runtime != nil {
			if err := model.runtime.Close(context.Background()); err != nil {
				slog.Debug("failed to close active session runtime", "error", err)
			}
		}
	}()
	if pendingErr != nil {
		model.addSystemEntry("Pending submission could not be checked: " + pendingErr.Error())
	}
	if err := model.restoreSubmission(ctx, pending); err != nil {
		model.addSystemEntry(err.Error())
	}
	defer model.cancelMCPAuthentication(false)
	defer model.modals.close()

	// Always restore terminal state (disable mouse tracking, leave alt screen, show cursor, reset attributes)
	// even if an unexpected panic or error occurs during execution.
	defer func() {
		_, _ = io.WriteString(out, "\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1006l\x1b[?2004l\x1b[?1049l\x1b[?25h\x1b[0m")
	}()
	defer func() {
		if err := terminalTitle.Clear(); err != nil {
			slog.Debug("failed to clear terminal title", "error", err)
		}
	}()

	// Run Bubble Tea v2 program (WithWindowSize provides a fallback size when launched
	// with non-TTY pipes; real TTYs automatically override it via term.GetSize).
	options := []tea.ProgramOption{
		tea.WithInput(in),
		tea.WithOutput(out),
		tea.WithWindowSize(120, 36),
		// A 300 tok/s stream carries about five tokens per frame at 60 fps; the
		// higher cap keeps streaming frames dense without extra render work, since
		// the renderer only repaints the cells that changed.
		tea.WithFPS(120),
	}
	if opts.TerminalContext != nil {
		options = append(options, tea.WithContext(opts.TerminalContext), tea.WithoutSignalHandler(), tea.WithWindowSize(opts.Size.Width, opts.Size.Height), tea.WithColorProfile(opts.ColorProfile))
	}
	program := tea.NewProgram(model, options...)
	if opts.Resizes != nil {
		done := make(chan struct{})
		defer close(done)
		go func() {
			for {
				select {
				case <-done:
					return
				case size, ok := <-opts.Resizes:
					if !ok {
						return
					}
					program.Send(size)
				}
			}
		}()
	}

	if _, err := program.Run(); err != nil {
		return fmt.Errorf("run TUI: %w", err)
	}
	if model.switchRequest != nil {
		return model.switchRequest
	}
	return nil
}
