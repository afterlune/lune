package cli

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/afterlune/lune/app/extensions/workflow/analysis"
	"io"
	"sort"
	"strings"

	"github.com/afterlune/lune/app/extensions/mcp"
	"github.com/afterlune/lune/app/extensions/workflow/goals"
	workflowplan "github.com/afterlune/lune/app/extensions/workflow/plan"
	"github.com/afterlune/lune/app/internal/engram"
	"github.com/afterlune/lune/app/internal/filemention"
	"github.com/afterlune/lune/app/internal/goalcmd"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/ext"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/resume"
	"github.com/afterlune/lune/app/internal/rewind"
	"github.com/afterlune/lune/app/internal/settings"
	"github.com/afterlune/lune/app/internal/slashcmd"
	"github.com/afterlune/lune/app/internal/taskdiff"
)

type cliRuntime interface {
	Close(context.Context) error
	SubmitTurn(context.Context, core.TurnRequest, core.SubmissionMode) (core.TurnSubmission, error)
	WaitTurn(context.Context, string) (core.TurnResult, error)
	SubscribeEvents(context.Context, int64) (<-chan core.Event, error)
	State(context.Context) (core.RuntimeState, error)
	Interrupt(context.Context, string) (bool, error)
	PauseRunning(context.Context, string) (bool, error)
	CancelWaitingTurns(context.Context, []string) ([]string, error)
	DiscardPaused(context.Context) (bool, error)
	ResolveApprovalDecision(context.Context, string, publictool.ApprovalDecision) error
	ListCommands(context.Context) ([]core.CommandInfo, error)
	ReadCommand(context.Context, string, core.CommandReadOptions) (core.CommandOutput, error)
	StopCommand(context.Context, string) (core.CommandOutput, error)
}

type cliCore interface {
	TaskChanges(context.Context, string, string, string, int) (taskdiff.Page, error)
	Workspace() string
	LatestSession(context.Context) (core.Session, bool, error)
	CreateSessionWithSettings(context.Context, json.RawMessage, core.SessionSettings) (core.Session, error)
	GetSession(context.Context, string) (core.Session, error)
	ListSessions(context.Context, int, bool) ([]core.Session, error)
	ForkSession(context.Context, string) (core.Session, error)
	DeleteSession(context.Context, string) error
	RewindSessionIfCurrent(context.Context, string, int, string) (int, error)
	SetSessionPermissionMode(context.Context, string, core.PermissionMode) error
	SetSessionTitle(context.Context, string, string) error
	OpenSessionRuntime(context.Context, string) (cliRuntime, error)
	Compact(context.Context, string) (core.CompactionResult, error)
	PermissionMode() core.PermissionMode
	SetPermissionMode(core.PermissionMode) error
	ProjectContextDefaults() core.ContextDefaults
	ListModelProfiles() []core.ModelOption
	DefaultModelProfile() string
	ModelForSession(context.Context, string) string
	ModifySessionSettings(context.Context, string, func(*core.SessionSettings) error) (core.SessionSettings, error)
	MCPServers() []mcp.ServerStatus
	EnableMCPServer(string) error
	DisableMCPServer(string) error
	AuthenticateMCPServer(context.Context, string) error
}

// cliHelpText renders the slash command table from the shared registry. The list
// is alphabetical so the registry can keep the TUI's semantic order.
func cliHelpText() string {
	commands := slashcmd.For(slashcmd.TargetCLI)
	sort.Slice(commands, func(i, j int) bool { return commands[i].Name < commands[j].Name })
	lines := []string{"Available commands:"}
	for _, command := range commands {
		description := command.Description
		if strings.TrimSpace(description) == "" {
			description = command.Summary
		}
		lines = append(lines, fmt.Sprintf("  %-24s %s", command.Usage, description))
	}
	return strings.Join(lines, "\n") + "\n"
}

// cliCommandNeedsSession reports slash commands that operate on a persisted
// session. The CLI stays in a draft until the first prompt creates the session.
func cliCommandNeedsSession(line string) bool {
	command, ok := slashcmd.Lookup(line)
	return ok && command.NeedsSession
}

// cliSessionLabel renders the session identifier for status output.
func cliSessionLabel(sessionID string) string {
	if sessionID == "" {
		return "(pending — created with your first message)"
	}
	return sessionID
}

type cliInputEvent struct {
	rune   rune
	escape bool
	err    error
}

type keyEventWatcher func() (<-chan cliInputEvent, func(), error)

func goalHostForClient(client cliCore) goals.Host {
	if host, ok := any(client).(goals.Host); ok {
		return host
	}
	if app, ok := client.(coreCLIApplication); ok && app.Core != nil {
		return app.Core
	}
	return nil
}

func runCoreChatLoop(client cliCore, reader *bufio.Reader, stdout, stderr io.Writer, watchKeys keyEventWatcher) error {
	return runCoreChatLoopWithOptions(client, reader, stdout, stderr, watchKeys, LaunchOptions{})
}

func runCoreChatLoopWithOptions(client cliCore, reader *bufio.Reader, stdout, stderr io.Writer, watchKeys keyEventWatcher, opts LaunchOptions) error {
	ctx := context.Background()

	var rewindPreview rewind.Preview
	var sessionID string
	var sessionTitle string
	var workspace string

	if opts.SessionID != "" {
		targetID := ""
		if s, err := client.GetSession(ctx, opts.SessionID); err == nil {
			targetID = s.ID
			sessionTitle = s.Title
			workspace = s.Workspace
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
			sessionTitle = matches[0].Title
			workspace = matches[0].Workspace
		}
		sessionID = targetID
	}

	// A draft session is created with the first prompt so launching the CLI never
	// persists an empty session.
	var pending settings.LastSessionSettings
	loadDraft := func() {
		pending = settings.LastSessionSettings{ReasoningEffort: settings.DefaultReasoningEffort}
		if opts.preferences == nil {
			return
		}
		last, err := opts.preferences.LastSessionSettings(client.Workspace())
		if err != nil {
			fmt.Fprintln(stderr, "Could not load workspace settings:", err)
			return
		}
		choice, notice := settings.ResolveDraft(last, client.ListModelProfiles(), client.DefaultModelProfile())
		if notice != "" {
			fmt.Fprintln(stderr, notice)
		}
		pending = choice
	}
	if sessionID == "" {
		loadDraft()
	}
	if opts.ModelProfile != "" {
		option, ok := settings.FindProfile(client.ListModelProfiles(), opts.ModelProfile)
		if !ok {
			return fmt.Errorf("unknown model profile %q", opts.ModelProfile)
		}
		if sessionID == "" {
			if pending.ModelProfile != option.Profile {
				pending.FastProfile = ""
			}
			pending.ModelProfile = option.Profile
			pending.Orchestrator.Enabled = false
		} else if _, err := settings.ApplyModelProfile(ctx, client, sessionID, option.Profile); err != nil {
			if errors.Is(err, core.ErrSessionInUse) {
				return printCommittedHistory(ctx, client, sessionID, stdout)
			}
			return fmt.Errorf("set model profile: %w", err)
		}
	}

	permissions := &cliPermissions{cliCore: client}
	if sessionID != "" {
		saved, err := client.GetSession(ctx, sessionID)
		if err != nil {
			return fmt.Errorf("load session permissions: %w", err)
		}
		permissions.bind(saved)
	} else {
		permissions.bind(core.Session{})
	}
	if opts.PermissionMode != "" {
		mode, err := slashcmd.ParsePermissionMode(string(opts.PermissionMode))
		if err != nil {
			return err
		}
		permissions.mode, permissions.planMode = mode, mode
	}

	planMode := opts.PlanMode
	permissions.plan = planMode

	var runtime cliRuntime
	if sessionID != "" {
		opened, err := client.OpenSessionRuntime(ctx, sessionID)
		if err != nil {
			if errors.Is(err, core.ErrSessionInUse) {
				return printCommittedHistory(ctx, client, sessionID, stdout)
			}
			return fmt.Errorf("open session runtime: %w", err)
		}
		runtime = opened
	}
	defer func() {
		if runtime != nil {
			_ = runtime.Close(context.Background())
		}
	}()

	remember := func(choice core.SessionSettings) {
		if opts.preferences == nil {
			return
		}
		p, err := opts.preferences.WorkspaceDefaults(client.Workspace(), false)
		if err == nil {
			if choice.ModelProfile != "" {
				err = p.SelectModel(choice.ModelProfile)
			} else {
				err = p.SetEffort(choice.ReasoningEffort)
			}
		}
		if err != nil {
			fmt.Fprintln(stderr, "Could not remember workspace settings:", err)
		}
	}
	ensureSession := func() error {
		if sessionID != "" {
			return nil
		}
		draft, err := pending.Draft()
		if err != nil {
			return err
		}
		if permissions.pendingPlan {
			extensions, err := workflowplan.SetPreferredPermissionMode(draft.Extensions, permissions.planMode)
			if err != nil {
				return err
			}
			draft.Extensions = extensions
		}
		if permissions.pending {
			draft.PermissionMode = string(permissions.mode)
		}
		created, err := client.CreateSessionWithSettings(ctx, json.RawMessage("null"), draft)
		if err != nil {
			return err
		}
		opened, err := client.OpenSessionRuntime(ctx, created.ID)
		if err != nil {
			if cleanupErr := client.DeleteSession(ctx, created.ID); cleanupErr != nil {
				return fmt.Errorf("%w (cleanup failed: %v)", err, cleanupErr)
			}
			return err
		}
		permissions.id, permissions.pending = created.ID, false
		sessionID, sessionTitle, workspace, runtime = created.ID, created.Title, created.Workspace, opened
		pending = settings.LastSessionSettings{}

		return nil
	}

	var backPlan bool
	var backDraft *cliPermissions
	bindAnalysis := func(target core.Session) error {
		var next cliRuntime
		if target.ID != "" {
			opened, err := client.OpenSessionRuntime(ctx, target.ID)
			if err != nil {
				return err
			}
			next = opened
		}
		if runtime != nil {
			_ = runtime.Close(context.Background())
		}
		runtime = next
		sessionID, sessionTitle = target.ID, target.Title
		permissions.bind(target)
		permissions.plan, planMode = false, false
		return nil
	}
	submitPrompt := func(text string) error {
		if err := ensureSession(); err != nil {
			fmt.Fprintf(stderr, "error: create session: %v\n", err)
			return nil
		}
		state, err := runtime.State(ctx)
		if err != nil {
			fmt.Fprintf(stderr, "error: inspect pending task: %v\n", err)
			return nil
		}
		if state.Task.Status == core.TaskRunning || state.Task.Status == core.TaskQueued {
			fmt.Fprintln(stderr, "A turn is already running or queued in this session.")
			return nil
		}
		effectiveWorkspace := workspace
		if effectiveWorkspace == "" {
			effectiveWorkspace = client.Workspace()
		}
		_, augmented := filemention.Expand(text, effectiveWorkspace)
		input, err := core.ParseTaskInput(augmented)
		if err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return nil
		}
		if state.Task.Status == core.TaskPaused {
			if _, err := runtime.DiscardPaused(ctx); err != nil {
				fmt.Fprintf(stderr, "error: discard paused task checkpoint: %v\n", err)
				return nil
			}
			fmt.Fprintln(stdout, "Discarded the paused checkpoint; starting a new turn.")
		}
		result, callErr, interrupted := respondCoreWithKeys(ctx, runtime, workspace, core.TurnRequest{Input: input, Extensions: workflowplan.TurnExtensions(planMode), PermissionMode: permissions.PermissionMode()}, watchKeys, stderr)
		return printCoreTaskResult(stdout, stderr, result.Response, callErr, interrupted)
	}

	for {
		if _, err := fmt.Fprint(stdout, "> "); err != nil {
			return fmt.Errorf("write prompt: %w", err)
		}
		line, readErr := reader.ReadString('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return fmt.Errorf("read input: %w", readErr)
		}
		line = strings.TrimSpace(line)
		if sessionID == "" && cliCommandNeedsSession(line) {
			fmt.Fprintln(stderr, "No session yet. Send a message first.")
			continue
		}
		// The shared registry is the single source of truth for which frontend
		// owns a command; anything it lists only for the TUI is refused here
		// instead of being sent to the model as a prompt.
		spec, known := slashcmd.Lookup(line)
		if known && !spec.In(slashcmd.TargetCLI) {
			fmt.Fprintf(stderr, "`%s` is only available in the full-screen TUI (run `lune --tui`).\n", spec.Name)
			continue
		}
		switch {
		case goalcmd.IsCommand(line):
			command, err := goalcmd.Parse(line)
			if err != nil {
				fmt.Fprintln(stderr, "error:", err)
				continue
			}
			if planMode && !command.AllowedInPlan() {
				fmt.Fprintln(stderr, "Exit Plan mode before starting or changing a goal.")
				continue
			}
			if sessionID == "" {
				if command.Action != "create" {
					fmt.Fprintln(stdout, goalcmd.Summary(nil))
					continue
				}
				if err := ensureSession(); err != nil {
					fmt.Fprintln(stderr, "error: create session:", err)
					continue
				}
			}
			command.PermissionMode = permissions.mode
			var goalRT goalcmd.Runtime
			if mgr, ok := runtime.(goalcmd.Runtime); ok {
				goalRT = mgr
			} else if host := goalHostForClient(client); host != nil && sessionID != "" {
				goalRT = goalcmd.SessionAdapter(goals.NewManager(host), sessionID)
			}
			if err := handleCoreCLIGoal(goalRT, runtime, workspace, command, watchKeys, stdout, stderr); err != nil {
				return err
			}
		case line == "/help":
			fmt.Fprint(stdout, cliHelpText())
		case line == "/exit":
			return nil
		case line == "/clear":
			fmt.Fprint(stdout, "\033[H\033[2J")
		case line == "/new":
			if runtime != nil {
				saved, err := client.GetSession(ctx, sessionID)
				if err != nil {
					fmt.Fprintln(stderr, "error: read current session settings:", err)
					continue
				}
				pending = settings.LastSessionSettings{ModelProfile: saved.Settings.ModelProfile, ReasoningEffort: saved.Settings.ReasoningEffort}
				if opts.preferences != nil {
					loadDraft()
				}
				_ = runtime.Close(context.Background())
				runtime = nil
			}
			sessionID, sessionTitle, workspace = "", "", ""
			permissions.bind(core.Session{})
			fmt.Fprintln(stdout, "New session")
		case line == "/plan":
			if !planMode {
				var goalRT goalcmd.Runtime
				if mgr, ok := runtime.(goalcmd.Runtime); ok {
					goalRT = mgr
				} else if host := goalHostForClient(client); host != nil && sessionID != "" {
					goalRT = goalcmd.SessionAdapter(goals.NewManager(host), sessionID)
				}
				if goalRT != nil {
					if goal, err := goalRT.GetGoal(ctx); err == nil && goal != nil && goal.Status == goals.StatusActive {
						if _, err := goalRT.PauseGoal(ctx); err != nil {
							fmt.Fprintln(stderr, "error: pause goal:", err)
							continue
						}
					}
				}
				planMode = true
				permissions.plan = true
				fmt.Fprintln(stdout, "Plan mode on")
			} else {
				planMode = false
				permissions.plan = false
				fmt.Fprintln(stdout, "Plan mode off")
			}
		case line == "/status":
			handleCoreCLIStatus(permissions, cliSessionLabel(sessionID), sessionTitle, planMode, stdout)
			if manager, ok := runtime.(goalcmd.Runtime); ok {
				if goal, err := manager.GetGoal(ctx); err == nil && goal != nil {
					fmt.Fprintln(stdout, goalcmd.Summary(goal))
				}
			}
		case line == "/context":
			handleCoreCLIContext(permissions, cliSessionLabel(sessionID), sessionTitle, planMode, stdout)
			if manager, ok := runtime.(goalcmd.Runtime); ok {
				if goal, err := manager.GetGoal(ctx); err == nil && goal != nil {
					fmt.Fprintln(stdout, goalcmd.Summary(goal))
				}
			}
		case line == "/memory" || strings.HasPrefix(line, "/memory "):
			fmt.Fprintln(stdout, engram.StatusMessage(client.MCPServers()))
		case spec.Name == "/ps":
			if len(strings.Fields(line)) != 1 {
				fmt.Fprintln(stderr, "Usage: /ps")
				continue
			}
			handleCoreCLIPS(runtime, stdout, stderr)
		case spec.Name == "/stop" || spec.Name == "/cancel-queue":
			handleTaskControl(ctx, runtime, spec.Name, strings.Fields(line)[1:], stdout, stderr)
		case spec.Name == "/stop-cmd":
			handleCoreCLIStop(runtime, line, stdout, stderr)
		case spec.Name == "/logs":
			handleCoreCLILogs(runtime, line, stdout, stderr)
		case line == "/export" || strings.HasPrefix(line, "/export "):
			handleCoreCLIExport(client, sessionID, line, stdout, stderr)
		case line == "/detail" || strings.HasPrefix(line, "/detail "):
			handleCoreCLIDetail(client, runtime, sessionID, line, stdout, stderr)
		case line == "/effort" || strings.HasPrefix(line, "/effort "):
			if choice := handleCoreCLIEffort(client, sessionID, line, planMode, stdout, stderr); choice != nil {
				remember(core.SessionSettings{ReasoningEffort: choice.ReasoningEffort})
			}
		case line == "/agents" || strings.HasPrefix(line, "/agents "):
			handleCoreCLIAgents(client, runtime, sessionID, line, stdout, stderr)
		case line == "/model" || strings.HasPrefix(line, "/model "):
			if choice := handleCoreCLIModel(client, sessionID, line, stdout, stderr); choice != nil {
				remember(*choice)
			}
		case line == "/sessions" || strings.HasPrefix(line, "/sessions "):
			handleCoreCLISessions(client, sessionID, line, stdout, stderr)
		case line == "/resume" || strings.HasPrefix(line, "/resume "):
			if runtime != nil {
				state, err := runtime.State(ctx)
				if err != nil {
					fmt.Fprintf(stderr, "error: inspect current session: %v\n", err)
					continue
				}
				if state.Task.Status == core.TaskRunning || state.Task.Status == core.TaskQueued {
					fmt.Fprintln(stderr, "Cannot switch sessions while a task is running or queued.")
					continue
				}
			}
			newID, newRuntime, resumeErr := handleCoreCLIResume(client, sessionID, line, stdout, stderr)
			if resumeErr != nil {
				var change *resume.Switch
				if errors.As(resumeErr, &change) {
					return change
				}
				fmt.Fprintf(stderr, "error: resume session: %v\n", resumeErr)
			} else if newRuntime != nil {
				s, err := client.GetSession(ctx, newID)
				if err != nil {
					_ = newRuntime.Close(ctx)
					fmt.Fprintf(stderr, "error: load session permissions: %v\n", err)
					continue
				}
				permissions.bind(s)
				if runtime != nil {
					_ = runtime.Close(context.Background())
				}
				sessionID = newID
				runtime = newRuntime
				sessionTitle, workspace = s.Title, s.Workspace
			}
		case line == "/drop" || strings.HasPrefix(line, "/drop "):
			handleCoreCLIDrop(client, sessionID, line, stdout, stderr)
		case line == "/title" || strings.HasPrefix(line, "/title "):
			sessionTitle = handleCoreCLITitle(client, sessionID, line, stdout, stderr)
		case line == "/rewind" || strings.HasPrefix(line, "/rewind "):
			handleCoreCLIRewind(client, sessionID, line, &rewindPreview, stdout, stderr)
		case line == "/task-diff" || strings.HasPrefix(line, "/task-diff "):
			handleTaskDiff(client, sessionID, line, stdout, stderr)
		case line == "/diff" || strings.HasPrefix(line, "/diff "):
			targetWorkspace := workspace
			if targetWorkspace == "" {
				targetWorkspace = client.Workspace()
			}
			handleCoreCLIDiff(targetWorkspace, line, stdout, stderr)
		case line == "/review" || strings.HasPrefix(line, "/review ") || line == "/diagnose" || strings.HasPrefix(line, "/diagnose "):
			app, ok := client.(coreCLIApplication)
			if !ok {
				fmt.Fprintln(stderr, "Analysis requires the local runtime.")
				continue
			}
			req := analysis.Request{Kind: "review", SourceSessionID: sessionID, SubmissionID: rand.Text()}
			if strings.HasPrefix(line, "/diagnose") {
				req.Kind = "diagnosis"
				req.SourceExecutionID = strings.TrimSpace(strings.TrimPrefix(line, "/diagnose"))
			} else {
				req.Path = strings.TrimSpace(strings.TrimPrefix(line, "/review"))
				if sessionID == "" {
					draft, err := pending.Draft()
					if err != nil {
						fmt.Fprintln(stderr, err)
						continue
					}
					req.Draft = draft
				}
			}
			svc := analysis.Service{Core: app.Core, Commands: app.commands, Limit: permissions.mode, NoInteractive: watchKeys == nil}
			target, err := svc.Start(ctx, req)
			if err != nil {
				fmt.Fprintln(stderr, "error: start analysis:", err)
				continue
			}
			if target.ID == "" {
				fmt.Fprintln(stdout, "No text changes to review. Git-ignored and binary files are excluded.")
				continue
			}
			backPlan = planMode
			backDraft = nil
			if sessionID == "" {
				prior := *permissions
				backDraft = &prior
			}
			if err := bindAnalysis(target); err != nil {
				fmt.Fprintln(stderr, "error: open analysis:", target.ID, err)
				continue
			}
			fmt.Fprintln(stdout, "Independent read-only analysis · /back to return")
			res, callErr, interrupt := runCLIExecution(ctx, runtime, workspace, watchKeys, stderr, func(bool) (core.TurnSubmission, error) {
				return core.TurnSubmission{ExecutionID: target.Analysis.ExecutionID}, nil
			})
			if err := printCoreTaskResult(stdout, stderr, res.Response, callErr, interrupt); err != nil {
				return err
			}
		case line == "/apply":
			app, ok := client.(coreCLIApplication)
			if !ok {
				fmt.Fprintln(stderr, "Analysis requires the local runtime.")
				continue
			}
			svc := analysis.Service{Core: app.Core, Commands: app.commands, NoInteractive: watchKeys == nil, Limit: opts.PermissionMode}
			sub, err := svc.Apply(ctx, sessionID, rand.Text())
			if err != nil {
				fmt.Fprintln(stderr, "Report not applied:", err)
				continue
			}
			target, err := app.SessionMetadata(ctx, sub.SessionID)
			if err == nil {
				err = bindAnalysis(target)
			}
			if err != nil {
				fmt.Fprintln(stderr, "Report accepted in", sub.SessionID, "but unable to open it:", err)
				continue
			}
			permissions.plan, planMode = backPlan, backPlan
			res, callErr, interrupt := runCLIExecution(ctx, runtime, workspace, watchKeys, stderr, func(bool) (core.TurnSubmission, error) { return sub, nil })
			if err := printCoreTaskResult(stdout, stderr, res.Response, callErr, interrupt); err != nil {
				return err
			}
		case line == "/back":
			saved, err := client.GetSession(ctx, sessionID)
			if err != nil || saved.Analysis == nil {
				fmt.Fprintln(stderr, "Open a review or diagnosis first.")
				continue
			}
			var target core.Session
			if saved.Analysis.SourceSessionID != "" {
				target, err = client.GetSession(ctx, saved.Analysis.SourceSessionID)
				if err != nil {
					fmt.Fprintln(stderr, "Source unavailable:", err)
					continue
				}
			}
			if err := bindAnalysis(target); err != nil {
				fmt.Fprintln(stderr, "Source unavailable:", err)
				continue
			}
			if sessionID == "" && backDraft != nil {
				*permissions = *backDraft
			}
			permissions.plan, planMode = backPlan, backPlan
			backDraft = nil
			fmt.Fprintln(stdout, "Returned without submitting work.")
		case line == "/mcp" || strings.HasPrefix(line, "/mcp "):
			handleCoreCLIMCP(client, line, stdout, stderr)
		case line == "/fork":
			newSession, err := client.ForkSession(ctx, sessionID)
			if err != nil {
				fmt.Fprintf(stderr, "error: fork session: %v\n", err)
			} else {
				newRuntime, openErr := client.OpenSessionRuntime(ctx, newSession.ID)
				if openErr != nil {
					fmt.Fprintf(stderr, "error: open session runtime: %v\n", openErr)
					if cleanupErr := client.DeleteSession(ctx, newSession.ID); cleanupErr != nil {
						fmt.Fprintf(stderr, "error: remove unused fork %s: %v\n", newSession.ID, cleanupErr)
					}
				} else {
					if runtime != nil {
						_ = runtime.Close(context.Background())
					}
					permissions.bind(newSession)
					sessionID, sessionTitle, workspace, runtime = newSession.ID, newSession.Title, newSession.Workspace, newRuntime
					fmt.Fprintf(stdout, "Forked · %s\n", sessionID)
				}
			}
		case line == "/permissions" || strings.HasPrefix(line, "/permissions "):
			handleCoreCLIPermissions(permissions, line, stdout, stderr)
		case line == "/toolchains" || strings.HasPrefix(line, "/toolchains "):
			handleCoreCLIToolchains(client.Workspace(), opts, line, stdout, stderr)
		case line == "/compact":
			fmt.Fprintln(stderr, "Compacting")
			compactCtx := ctx
			if planMode {
				compactCtx = ext.WithExecutionRole(compactCtx, "planning")
			}
			result, err := client.Compact(compactCtx, sessionID)
			if err != nil {
				fmt.Fprintf(stderr, "error: compact conversation: %v\n", err)
			} else if !result.Compacted {
				fmt.Fprintln(stdout, "Nothing to compact")
			} else {
				fmt.Fprintln(stdout, formatCLIManualCompactionResult(result))
			}
		case line == "":
		default:
			// Anything that is not a registered command, including text that merely
			// starts with "/" (for example a pasted absolute path), is a prompt.
			if err := submitPrompt(line); err != nil {
				return err
			}
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
	}
}
