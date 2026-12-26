package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	modeladapters "github.com/afterlune/lune/app/adapters/model"
	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	"github.com/afterlune/lune/app/extensions/mcp"
	sandboxexec "github.com/afterlune/lune/app/extensions/sandbox/executor"
	workspacefs "github.com/afterlune/lune/app/extensions/workspace"
	"github.com/afterlune/lune/app/internal/bootstrap"
	"github.com/afterlune/lune/app/internal/cli"
	"github.com/afterlune/lune/app/internal/engram"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/modelauth"
	"github.com/afterlune/lune/app/internal/resume"
	"github.com/afterlune/lune/app/internal/settings"
	"github.com/afterlune/lune/app/internal/toolchains"
	"github.com/afterlune/lune/app/internal/tui"
)

// maxPipedStdinBytes limits the maximum data read from standard input pipe (10 MB).
const maxPipedStdinBytes = 10 * 1024 * 1024

var runOneShot = RunOneShot

// Run executes the application using os.Args[1:] and standard I/O streams.
func Run() error {
	if len(os.Args) == 2 && os.Args[1] == "__local-service" {
		return ServeLocal()
	}
	return RunWithStreams(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
}

// RunWithStreams executes the application with custom arguments and streams.
func RunWithStreams(args []string, stdin *os.File, stdout, stderr io.Writer) error {
	if len(args) > 0 && args[0] == "isolate" {
		return runIsolation(args[1:], stdin, stdout)
	}
	if len(args) > 0 && args[0] == "web" {
		return runWeb(args[1:], stdout, stderr)
	}
	if len(args) > 1 && args[0] == "session" && args[1] == "check" {
		return runSessionCheck(args[2:], stdout)
	}
	flags, err := ParseFlags(args)
	if err != nil {
		return err
	}

	if flags.Help {
		PrintHelp(stdout)
		return nil
	}

	if flags.Version {
		PrintVersion(stdout)
		return nil
	}

	slog.SetDefault(slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))

	workspace := flags.Workspace
	if workspace == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return fmt.Errorf("get workspace: %w", err)
		}
		workspace = cwd
	}
	if flags.Rebind {
		return runWorkspaceRebind(workspace, flags.SessionID, stdout, stderr)
	}

	if flags.Resume {
		var target resume.Target
		if flags.SessionID == "" && !flags.ForceCLI && (flags.ForceTUI || useTUI(stdin, stdout)) {
			target, err = tui.PickSession(workspace, flags.ResumeAll, stdin, stdout)
		} else {
			target, err = resume.Lookup(context.Background(), workspace, flags.ResumeAll, flags.SessionID, stdout, stderr)
		}
		if err != nil || target.ID == "" {
			return err
		}
		workspace, flags.SessionID = target.Workspace, target.ID
		if !flags.ForceCLI && !flags.ForceTUI && !isTerminal(stdin) {
			return errors.New("resuming a session requires a terminal or explicit --cli")
		}
	}

	// Read standard input if piped (non-terminal), unless interactive --cli or --tui
	// was explicitly requested without a positional prompt.
	var pipedInput string
	if !flags.Resume && ((!flags.ForceCLI && !flags.ForceTUI) || flags.Prompt != "") {
		var err error
		pipedInput, err = readPipedStdin(stdin)
		if err != nil {
			return err
		}
	}

	if flags.Prompt == "-" {
		flags.Prompt = ""
	}

	effectivePrompt := combinePromptAndStdin(flags.Prompt, pipedInput)

	// Decide execution mode:
	// 1. One-Shot mode (if prompt or piped input is provided)
	// 2. Interactive TUI or CLI mode
	isOneShot := effectivePrompt != ""

	// Determine if interactive TUI should be used
	interactive := false
	if !isOneShot && flags.A2AListen == "" {
		if flags.ForceTUI {
			interactive = true
		} else if flags.ForceCLI {
			interactive = false
		} else {
			if stdin == nil || !isTerminal(stdin) {
				return errors.New("no prompt provided and standard input is empty (run 'lune --help' for usage)")
			}
			interactive = useTUI(stdin, stdout)
		}
	}

	// Reuse the reader so a workspace handoff cannot discard buffered CLI lines.
	var input io.Reader
	if stdin != nil {
		input = stdin
		if !interactive {
			input = bufio.NewReader(stdin)
		}
	}
	var fallback *resume.Target
	for {
		err = runWorkspace(flags, workspace, effectivePrompt, interactive, input, stdout, stderr)
		var change *resume.Switch
		if errors.As(err, &change) {
			fallback = &change.From
			flags.ModelProfile, flags.PermissionMode, flags.PlanMode = "", "", false
			flags.Resume = true
			workspace, flags.SessionID = change.To.Workspace, change.To.ID
			continue
		}
		if err != nil && fallback != nil {
			fmt.Fprintf(stderr, "Cannot resume in %q: %v. Restoring previous workspace.\n", workspace, err)
			workspace, flags.SessionID = fallback.Workspace, fallback.ID
			fallback = nil
			continue
		}
		return err
	}
}

func runWorkspaceRebind(workspace, sessionID string, stdout, stderr io.Writer) (runErr error) {
	client, err := newCoreWithDiagnostics(workspace, stderr)
	if err != nil {
		return err
	}
	defer func() {
		runErr = errors.Join(runErr, client.Close(context.Background()))
	}()
	rebound, err := client.RebindSession(context.Background(), sessionID)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "Rebound session %s to the current workspace. Conversation history was retained; approvals, path grants, and cached context were cleared.\n", rebound.ID)
	return err
}

func runWorkspace(flags CLIFlags, workspace, effectivePrompt string, interactive bool, input io.Reader, stdout, stderr io.Writer) (runErr error) {
	var err error
	if flags.Resume && flags.SessionID != "" {
		// Avoid creating an empty workspace if a mount disappeared while browsing.
		if _, err := os.Stat(workspace); err != nil {
			return err
		}
		stateDir, err := workspacefs.StateDir(workspace)
		if err != nil {
			return err
		}
		if _, err := os.Stat(filepath.Join(stateDir, sqlite.DatabaseFile)); err != nil {
			return err
		}
	}
	isOneShot := effectivePrompt != ""
	sharedTerminal := interactive && !flags.NoSandbox && input == os.Stdin && stdout == os.Stdout && useTUI(os.Stdin, os.Stdout)
	if interactive && !sharedTerminal {
		logPath, err := tuiAgentLogPath(workspace)
		if err != nil {
			return fmt.Errorf("resolve TUI log path: %w", err)
		}
		logFile, err := newRotatingLogWriter(logPath, tuiLogMaxBytes, tuiLogBackupCount)
		if err != nil {
			return fmt.Errorf("open TUI log: %w", err)
		}
		defer func() { runErr = errors.Join(runErr, logFile.Close()) }()

		previousLogger := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(logFile, &slog.HandlerOptions{Level: slog.LevelInfo})))
		defer slog.SetDefault(previousLogger)
	}

	var client *bootstrap.Runtime
	var connections tui.ModelConnections
	var catalog *terminalCatalog
	var connectionNotice string
	if flags.A2AListen != "" {
		if flags.PermissionMode == "" {
			flags.PermissionMode = core.PermissionWorkspace
		}
		config, configErr := workspaceCoreConfig(workspace, stderr)
		if configErr != nil {
			return configErr
		}
		config.PermissionCeiling = flags.PermissionMode
		client, err = startCore(config, findSandboxHelper(), flags.NoSandbox, stderr)
	} else {
		userStore, storeErr := settings.OpenUser()
		if storeErr == nil {
			defer userStore.Close()
		}
		manager := modelauth.New(userStore)
		connections.Manager = manager
		ctx := context.Background()
		base, configErr := localBase(userStore, workspace, stderr)
		if configErr != nil {
			return configErr
		}
		project, ready, configErr := withTerminalAccounts(ctx, manager, stderr, base)
		if configErr != nil {
			return configErr
		}
		if !ready {
			if !interactive {
				return errors.New("no model is connected; run lune in a terminal and use /login, or configure a provider in config.json")
			}
			notice, setupErr := tui.RunModelSetup(connections, input, stdout)
			if setupErr != nil || notice == "" {
				return setupErr
			}
			connectionNotice = notice
			project, ready, configErr = withTerminalAccounts(ctx, manager, stderr, base)
			if configErr != nil {
				return configErr
			}
			if !ready {
				return errors.New("no model connection could be loaded; reopen lune and use /login")
			}
		}
		if sharedTerminal {
			return attachTerminal(workspace, flags, connectionNotice)
		}
		if interactive {
			catalog = newTerminalCatalog(userStore, manager, base)
			catalog.apply(&project.Models)
		}
		var config core.Config
		config, err = workspaceProjectCoreConfig(workspace, project, !isOneShot)
		if err != nil {
			return err
		}
		config.ProtocolAdapters = []model.ProtocolAdapter{manager.Adapter()}
		client, err = startCore(config, findSandboxHelper(), flags.NoSandbox, stderr)
		if interactive {
			connections.Reload = func(ctx context.Context) error { return catalog.reload(ctx, client.Core) }
		}
	}
	if err != nil {
		return err
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if flags.A2AListen != "" {
			runErr = errors.Join(runErr, client.Shutdown(cleanupCtx))
			return
		}
		runErr = errors.Join(runErr, client.Close(cleanupCtx))
	}()

	if flags.A2AListen != "" {
		token := os.Getenv("LUNE_A2A_TOKEN")
		if err := validateA2AListen(flags.A2AListen, token); err != nil {
			return err
		}
		if err := client.SetPermissionMode(flags.PermissionMode); err != nil {
			return err
		}
		fmt.Fprintf(stderr, "Lune A2A server listening on %s\n", flags.A2AListen)
		return runA2AServer(client.Core, flags.A2AListen, token)
	}
	// An unattended run has nobody to answer an approval prompt, so it must not
	// inherit the interactive default: runOneShot applies its own conservative
	// default instead. Interactive terminal sessions default to workspace.
	if isOneShot {
		return runOneShot(client.Core, effectivePrompt, flags, stdout, stderr)
	}
	if err := checkResumeTarget(context.Background(), client.Core, flags); err != nil {
		return err
	}
	if flags.PermissionMode == "" {
		if err := client.SetPermissionMode(core.PermissionWorkspace); err != nil {
			return fmt.Errorf("set default terminal permission mode: %w", err)
		}
	}

	if interactive {
		refreshCtx, cancel := context.WithCancel(context.Background())
		result := make(chan error, 1)
		done := make(chan struct{})
		go func() { defer close(done); result <- catalog.refresh(refreshCtx, client.Core) }()
		defer func() { cancel(); <-done }()
		connections.Refreshed = result
		return tui.RunWithOptions(client.Core, tui.LaunchOptions{
			MCP:                   client,
			Commands:              client,
			Toolchains:            client,
			SpinnerVerbs:          userSpinnerVerbs(),
			NoSandbox:             flags.NoSandbox,
			ModelConnections:      connections,
			ModelConnectionNotice: connectionNotice,
			SessionID:             flags.SessionID,
			ModelProfile:          flags.ModelProfile,
			PermissionMode:        flags.PermissionMode,
			PlanMode:              flags.PlanMode,
			Input:                 input,
			Output:                stdout,
		})
	}

	return cli.RunWithOptions(client.Core, cli.LaunchOptions{
		MCP:            client,
		Commands:       client,
		Toolchains:     client,
		SessionID:      flags.SessionID,
		ModelProfile:   flags.ModelProfile,
		PermissionMode: flags.PermissionMode,
		PlanMode:       flags.PlanMode,
		Stdin:          input,
		Stdout:         stdout,
		Stderr:         stderr,
	})
}

// Resume has already resolved any user-provided prefix. A workspace handoff
// must open that exact session even when the target changes during startup.
func checkResumeTarget(ctx context.Context, client *core.Core, flags CLIFlags) error {
	if flags.Resume && flags.SessionID != "" {
		saved, err := client.GetSession(ctx, flags.SessionID)
		if err != nil {
			return fmt.Errorf("open saved session: %w", err)
		}
		if saved.Archived || saved.Workspace != client.Workspace() {
			return errors.New("session is no longer available in this workspace")
		}
	}
	return nil
}

// readPipedStdin reads standard input if it is connected to a pipe or file redirection.
// If stdin is nil or is connected to a terminal (character device), it returns empty string without reading.
func readPipedStdin(stdin *os.File) (string, error) {
	return readPipedStdinWithLimit(stdin, maxPipedStdinBytes)
}

func readPipedStdinWithLimit(stdin *os.File, limit int64) (string, error) {
	if stdin == nil || isTerminal(stdin) {
		return "", nil
	}

	reader := io.LimitReader(stdin, limit+1)
	data, err := io.ReadAll(reader)
	if err != nil {
		return "", fmt.Errorf("read standard input: %w", err)
	}

	if int64(len(data)) > limit {
		return "", fmt.Errorf("piped standard input exceeds maximum allowed size of %d MB", limit/(1024*1024))
	}

	return string(data), nil
}

// combinePromptAndStdin combines an optional command line prompt with piped standard input.
func combinePromptAndStdin(prompt, stdinText string) string {
	prompt = strings.TrimSpace(prompt)
	stdinText = strings.TrimSpace(stdinText)

	if prompt == "" {
		return stdinText
	}
	if stdinText == "" {
		return prompt
	}

	return prompt + "\n\n---\n" + stdinText
}

func useTUI(stdin *os.File, stdout io.Writer) bool {
	stdoutFile, ok := stdout.(*os.File)
	if !ok {
		return false
	}
	return isTerminal(stdin) && isTerminal(stdoutFile)
}

func isTerminal(file *os.File) bool {
	if file == nil {
		return false
	}
	info, err := file.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func newCore(workspace string, noSandbox ...bool) (*core.Core, error) {
	rt, err := newCoreWithDiagnostics(workspace, os.Stderr, noSandbox...)
	if err != nil {
		return nil, err
	}
	return rt.Core, nil
}

func newCoreWithDiagnostics(workspace string, diagnostics io.Writer, noSandbox ...bool) (*bootstrap.Runtime, error) {
	return openCore(workspace, diagnostics, len(noSandbox) > 0 && noSandbox[0], false)
}

func openCore(workspace string, diagnostics io.Writer, allowLocalCommand, exclusive bool) (*bootstrap.Runtime, error) {
	config, err := workspaceCoreConfig(workspace, diagnostics)
	if err != nil {
		return nil, err
	}
	config.ExclusiveState = exclusive
	return startCore(config, findSandboxHelper(), allowLocalCommand, diagnostics)
}

func startCore(config core.Config, sandboxHelperPath string, allowLocalCommand bool, diagnostics io.Writer) (*bootstrap.Runtime, error) {
	adapters, err := modeladapters.WithOverrides(config.ProtocolAdapters)
	if err != nil {
		return nil, fmt.Errorf("initialize Lune: %w", err)
	}
	config.ProtocolAdapters = adapters
	var sqlStore *sqlite.Store
	if config.SessionStore == nil {
		stateDir := config.StateDir
		if stateDir == "" && config.Workspace != "" {
			stateDir, err = workspacefs.StateDir(config.Workspace)
			if err != nil {
				return nil, fmt.Errorf("resolve workspace state directory: %w", err)
			}
		}
		if stateDir != "" {
			sqlStore, err = sqlite.Open(context.Background(), stateDir, sqlite.Options{Exclusive: config.ExclusiveState})
			if err != nil {
				return nil, fmt.Errorf("initialize Lune storage: %w", err)
			}
			config.StateDir = sqlStore.StateDir()
			config.SessionStore = sqlStore.Session()
			if config.WorkspaceCoordinator == nil {
				config.WorkspaceCoordinator = sqlStore
			}
			if config.LeaseGuard == nil {
				config.LeaseGuard = sqlStore
			}
			config.ShutdownHooks = append(config.ShutdownHooks, sqlStore.ShutdownHook())
		}
	}
	if config.CommandExecutor == nil && !allowLocalCommand && os.Getenv("LUNE_ALLOW_LOCAL_COMMAND") != "1" {
		config.CommandExecutor = sandboxexec.SandboxedCommandExecutor{HelperPath: sandboxHelperPath}
		if config.Require == nil {
			config.Require = make(map[string][]core.Capability)
		}
		config.Require["exec.command"] = append(config.Require["exec.command"], "sandbox-policy")
	}
	var toolchainRoots []string
	if userStore, storeErr := settings.OpenUser(); storeErr == nil {
		if stored, found, err := userStore.LoadWorkspaceCommandToolchainPaths(config.Workspace); err == nil && found {
			toolchainRoots = toolchains.AvailablePaths(stored)
		} else {
			toolchainRoots = toolchains.AutoDetectRoots()
		}
		userStore.Close()
	} else {
		toolchainRoots = toolchains.AutoDetectRoots()
	}
	client, err := bootstrap.New(bootstrap.Config{
		Config:                config,
		CommandToolchainPaths: toolchainRoots,
		SandboxHelperPath:     sandboxHelperPath,
		AllowLocalCommand:     allowLocalCommand,
	})
	if err != nil {
		if sqlStore != nil {
			_ = sqlStore.Close()
		}
		return nil, fmt.Errorf("initialize Lune: %w", err)
	}
	enableCoreIntegrations(client, config, diagnostics)
	return client, nil
}

func workspaceCoreConfig(workspace string, diagnostics io.Writer) (core.Config, error) {
	projectConfig, _, err := loadUserProjectConfigWithDiagnostics(diagnostics)
	if err != nil {
		return core.Config{}, err
	}
	return workspaceProjectCoreConfig(workspace, projectConfig, false)
}

const progressNarrationInstructions = `During multi-step work, write 1-2 brief, factual sentences in the user's language before tool or command batches to state what you found and what you are about to do next. Skip narration for trivial single lookups or direct answers.`

func hostPersonalInstructions(servers map[string]mcp.ServerConfig, includeNarration bool) string {
	memory := engram.Instructions(servers)
	if !includeNarration {
		return memory
	}
	if memory == "" {
		return progressNarrationInstructions
	}
	return progressNarrationInstructions + "\n\n" + memory
}

func projectMCPServers(projectConfig core.ProjectConfig) map[string]mcp.ServerConfig {
	servers, err := bootstrap.MCPServersFromProject(projectConfig)
	if err != nil {
		return nil
	}
	return servers
}

func workspaceProjectCoreConfig(workspace string, projectConfig core.ProjectConfig, includeNarration bool) (core.Config, error) {
	stateDir, err := workspacefs.StateDir(workspace)
	if err != nil {
		return core.Config{}, err
	}
	var toolchainRoots []string
	userStore, storeErr := settings.OpenUser()
	if storeErr == nil {
		if err := userStore.TouchWorkspace(workspace); err != nil {
			slog.Warn("record recent workspace", "workspace", workspace, "error", err)
		}
		if stored, found, err := userStore.LoadWorkspaceCommandToolchainPaths(workspace); err == nil && found {
			toolchainRoots = toolchains.AvailablePaths(stored)
		} else {
			toolchainRoots = toolchains.AutoDetectRoots()
			if len(toolchainRoots) > 0 {
				_ = userStore.SaveWorkspaceCommandToolchainPaths(workspace, toolchainRoots)
			}
		}
		defer userStore.Close()
	} else {
		toolchainRoots = toolchains.AutoDetectRoots()
	}

	return core.Config{
		Workspace:            workspace,
		StateDir:             stateDir,
		Logger:               slog.Default(),
		PersonalInstructions: hostPersonalInstructions(projectMCPServers(projectConfig), includeNarration),
		ProjectConfig:        &projectConfig,
	}, nil
}

func enableCoreIntegrations(client engram.MCPController, config core.Config, diagnostics io.Writer) {
	if config.ProjectConfig == nil {
		return
	}
	if err := engram.EnsureEnabled(client, projectMCPServers(*config.ProjectConfig)); err != nil && diagnostics != nil {
		fmt.Fprintln(diagnostics, "warning: Engram MCP could not be connected; continuing without automatic memory. Check `/mcp list` or retry with `/mcp enable engram`.")
	}
}

func loadUserProjectConfigWithDiagnostics(diagnostics io.Writer) (core.ProjectConfig, string, error) {
	configDirectory, err := settings.UserSettingsDirectory()
	if err != nil {
		return core.ProjectConfig{}, "", fmt.Errorf("find user configuration directory: %w", err)
	}
	configPath := filepath.Join(configDirectory, "config.json")
	data, err := os.ReadFile(configPath)
	if err != nil {
		return core.ProjectConfig{}, configPath, fmt.Errorf("read user config %s: %w; copy config.example.json there and edit it", configPath, err)
	}
	document, err := prepareValidatedUserConfig(configPath, data, diagnostics)
	if err != nil {
		return core.ProjectConfig{}, configPath, fmt.Errorf("prepare user config %s: %w", configPath, err)
	}
	var projectConfig core.ProjectConfig
	if err := json.Unmarshal(document, &projectConfig); err != nil {
		return core.ProjectConfig{}, configPath, fmt.Errorf("parse user config %s: %w", configPath, err)
	}
	return projectConfig, configPath, nil
}

func findSandboxHelper() string {
	helperName := "lune-sandbox"
	if runtime.GOOS == "windows" {
		helperName += ".exe"
	}
	if executablePath, err := os.Executable(); err == nil {
		installedPath := filepath.Join(filepath.Dir(executablePath), helperName)
		if info, err := os.Stat(installedPath); err == nil && info.Mode().IsRegular() {
			return installedPath
		}
	}
	return ""
}

func tuiAgentLogPath(workspace string) (string, error) {
	stateDir, err := workspacefs.StateDir(workspace)
	if err != nil {
		return "", err
	}
	return filepath.Join(stateDir, "logs", "tui.log"), nil
}

// UI preferences are independent of the Core project schema.
func userSpinnerVerbs() tui.SpinnerVerbs {
	dir, err := settings.UserSettingsDirectory()
	if err != nil {
		return tui.SpinnerVerbs{}
	}
	data, err := os.ReadFile(filepath.Join(dir, "config.json"))
	var cfg struct{ SpinnerVerbs tui.SpinnerVerbs }
	if err != nil || json.Unmarshal(data, &cfg) != nil {
		return tui.SpinnerVerbs{}
	}
	return cfg.SpinnerVerbs
}
