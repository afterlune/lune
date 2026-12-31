// Package slashcmd is the single source of truth for the slash commands the TUI
// and the line-oriented CLI expose. It carries metadata only: dispatch, modal
// handling and subcommand rules stay in each frontend.
package slashcmd

import (
	"slices"
	"strings"
)

// Target marks the frontends that list a command in autocomplete and help output.
type Target uint8

const (
	// TargetTUI marks commands the Bubble Tea interface lists.
	TargetTUI Target = 1 << iota
	// TargetCLI marks commands the line-oriented interface lists.
	TargetCLI
)

// Command is one slash command entry. Usage and Description feed the CLI help
// table, Summary feeds TUI completion and /help; the two frontends word their
// help differently, so both texts are kept instead of forcing one wording.
type Command struct {
	// Name includes the leading slash, e.g. "/model".
	Name string
	// Summary is the one-line TUI description.
	Summary string
	// Usage is the CLI help usage column, e.g. "/model [profile]".
	Usage string
	// Description is the CLI help description.
	Description string

	Targets Target

	// AvailableDuringTask keeps the command listed and runnable while a task is
	// running. Subcommand-level limits are enforced by the frontend.
	AvailableDuringTask bool

	// BlockedDuringTask explains why a command stays unavailable while a task is
	// running. An empty value falls back to the frontend's generic message.
	BlockedDuringTask string

	// NeedsSession marks commands the CLI refuses until the first message creates
	// a session.
	NeedsSession bool
	// DraftOK keeps a NeedsSession command usable in a TUI draft session, either
	// because it defers the change until the session exists or because it simply
	// has nothing to act on yet.
	DraftOK bool
}

// In reports whether the command is listed for the given frontend.
func (c Command) In(target Target) bool {
	return c.Targets&target != 0
}

// registry keeps the TUI order: it is the order users see while typing, so it
// groups related commands instead of sorting them alphabetically.
var registry = []Command{
	{Name: "/new", Summary: "start a new chat during a conversation", Usage: "/new", Description: "Start a fresh draft session (saved with your first message).", Targets: TargetTUI | TargetCLI, BlockedDuringTask: "Cannot start a new session while a task is running."},
	{Name: "/clear", Summary: "clear transcript history from the current view", Usage: "/clear", Description: "Clear terminal screen.", Targets: TargetTUI | TargetCLI},
	{Name: "/plan", Summary: "toggle Plan mode with its permission preset", Usage: "/plan", Description: "Toggle planning instructions. Choose read-only in /permissions for enforced isolation.", Targets: TargetTUI | TargetCLI},
	{Name: "/goal", Summary: "view or manage a persistent goal: objective, edit, budget, pause, resume, clear", Usage: "/goal [objective|subcommand]", Description: "Manage a persistent goal; optional --tokens N counts uncached input plus output, not money.", Targets: TargetTUI | TargetCLI, AvailableDuringTask: true},
	{Name: "/permissions", Summary: "choose Normal and Plan permissions: read-only, workspace, full-access", Usage: "/permissions [mode]", Description: "Show or set mode: read-only, workspace, full-access.", Targets: TargetTUI | TargetCLI, AvailableDuringTask: true},
	{Name: "/toolchains", Summary: "view or manage authorized command toolchains: list, detect, refresh", Usage: "/toolchains [list|detect|refresh]", Description: "View or manage authorized command toolchains.", Targets: TargetTUI | TargetCLI, AvailableDuringTask: true},
	{Name: "/model", Summary: "choose an active model profile", Usage: "/model [profile]", Description: "View or change active model profile.", Targets: TargetTUI | TargetCLI, AvailableDuringTask: true, NeedsSession: true, DraftOK: true},
	{Name: "/orchestrator", Summary: "choose planning, execution and subagent models", Usage: "/orchestrator", Description: "Configure role models, reasoning effort and plan execution.", Targets: TargetTUI, DraftOK: true},
	{Name: "/effort", Summary: "choose the reasoning effort level interactively", Usage: "/effort [level]", Description: "View or set model reasoning effort: none, minimal, low, medium, high, xhigh, max (default: max).", Targets: TargetTUI | TargetCLI, AvailableDuringTask: true, NeedsSession: true, DraftOK: true},
	{Name: "/fast", Summary: "toggle faster processing for supported models", Usage: "/fast [on|off]", Targets: TargetTUI, AvailableDuringTask: true, NeedsSession: true, DraftOK: true},
	{Name: "/theme", Summary: "choose a persisted theme: auto, dark, light", Targets: TargetTUI, AvailableDuringTask: true},
	{Name: "/agents", Summary: "inspect live agents and their context, cache, speed, and usage", Usage: "/agents [id]", Description: "Inspect live agents and subagents in this session.", Targets: TargetTUI | TargetCLI, AvailableDuringTask: true, NeedsSession: true},
	{Name: "/ps", Summary: "list session commands", Usage: "/ps", Description: "List foreground and background commands.", Targets: TargetTUI | TargetCLI, AvailableDuringTask: true, NeedsSession: true},
	{Name: "/stop", Summary: "pause the running task", Usage: "/stop", Description: "Pause the current task for recovery without cancelling queued tasks.", Targets: TargetTUI | TargetCLI, AvailableDuringTask: true, NeedsSession: true},
	{Name: "/stop-cmd", Summary: "stop a command or all active commands", Usage: "/stop-cmd [id|prefix|all]", Description: "Stop running commands.", Targets: TargetTUI | TargetCLI, AvailableDuringTask: true, NeedsSession: true},
	{Name: "/logs", Summary: "choose a process to inspect, or use /logs <id>", Usage: "/logs [id|prefix] [--tail N | --cursor BYTE]", Description: "View the latest command output or read a page at a byte offset.", Targets: TargetTUI | TargetCLI, AvailableDuringTask: true, NeedsSession: true},
	{Name: "/login", Summary: "connect a model account", Usage: "/login", Description: "Connect ChatGPT or OpenRouter in your browser.", Targets: TargetTUI, DraftOK: true},
	{Name: "/logout", Summary: "disconnect a model account", Usage: "/logout", Description: "Remove a connected model account from this terminal.", Targets: TargetTUI, DraftOK: true},
	{Name: "/sessions", Summary: "list or search recent sessions in this workspace", Usage: "/sessions [query]", Description: "List or search recent sessions in this workspace.", Targets: TargetTUI | TargetCLI, AvailableDuringTask: true},
	{Name: "/resume", Summary: "switch to a saved session or open the session switcher", Usage: "/resume [--all] [id|prefix]", Description: "Resume a saved session. Use --all to include other workspaces.", Targets: TargetTUI | TargetCLI, BlockedDuringTask: "Cannot switch sessions while a task is running. Cancel or wait for it to finish."},
	{Name: "/drop", Summary: "choose a saved session to delete with confirmation", Usage: "/drop [id|prefix]", Description: "Delete a saved session.", Targets: TargetTUI | TargetCLI, BlockedDuringTask: "Cannot delete sessions while a task is running."},
	{Name: "/detail", Summary: "open tool output pager modal: /detail [index]", Usage: "/detail [index]", Description: "View full output of a tool call.", Targets: TargetTUI | TargetCLI, AvailableDuringTask: true, NeedsSession: true, DraftOK: true},
	{Name: "/recovery", Summary: "automatic model recovery", Usage: "/recovery [task] [inherit|off|safe|auto|persistent]", Description: "Choose recovery for future turns or for the next manual retry of a waiting task. Persistent retries may incur repeated charges.", Targets: TargetTUI, AvailableDuringTask: true, DraftOK: true},
	{Name: "/title", Summary: "view or set custom title for this session", Usage: "/title [name]", Description: "View or set custom title for this session.", Targets: TargetTUI | TargetCLI, AvailableDuringTask: true, NeedsSession: true, DraftOK: true},
	{Name: "/export", Summary: "export session transcript: /export [md|html|jsonl] [file]", Usage: "/export [md|html|jsonl] [path]", Description: "Export session conversation transcript to a file.", Targets: TargetTUI | TargetCLI, NeedsSession: true},
	{Name: "/context", Summary: "show context window budget, system rules, and capabilities", Usage: "/context", Description: "Show context window budget, system rules, and capabilities.", Targets: TargetTUI | TargetCLI, AvailableDuringTask: true},
	{Name: "/task-diff", Summary: "inspect this task’s recorded file changes", Usage: "/task-diff [executionID]", Description: "Show net workspace changes by built-in file tools in a task.", Targets: TargetTUI | TargetCLI, AvailableDuringTask: true, NeedsSession: true},
	{Name: "/diff", Summary: "inspect git code changes in workspace modal (Ctrl+D)", Usage: "/diff [path]", Description: "Inspect git code changes in workspace.", Targets: TargetTUI | TargetCLI, AvailableDuringTask: true},
	{Name: "/apply", Summary: "send a verified report to its source", Usage: "/apply", Description: "Execute the original verified report in its idle source session using the source permissions.", Targets: TargetTUI | TargetCLI, NeedsSession: true},
	{Name: "/back", Summary: "return from an analysis", Usage: "/back", Description: "Return to the source session or draft without submitting work.", Targets: TargetTUI | TargetCLI, NeedsSession: true, AvailableDuringTask: true},
	{Name: "/diagnose", Summary: "open an independent task diagnosis", Usage: "/diagnose [executionID]", Description: "Diagnose an execution in a separate read-only session.", Targets: TargetTUI | TargetCLI, NeedsSession: true, AvailableDuringTask: true},
	{Name: "/review", Summary: "run a read-only model review of workspace changes", Usage: "/review [path]", Description: "Open a separate read-only review. Use /back to return without running work.", Targets: TargetTUI | TargetCLI, DraftOK: true},
	{Name: "/mcp", Summary: "list and interactively manage external MCP servers", Usage: "/mcp [list|enable|disable|auth]", Description: "Manage external MCP servers.", Targets: TargetTUI | TargetCLI, AvailableDuringTask: true},
	{Name: "/cancel-queue", Summary: "cancel the latest waiting input or all waiting inputs", Usage: "/cancel-queue [all]", Description: "Cancel the latest waiting input or all waiting inputs without interrupting the active task.", NeedsSession: true, Targets: TargetTUI | TargetCLI, AvailableDuringTask: true},
	{Name: "/compact", Summary: "compact older conversation history", Usage: "/compact", Description: "Compact older conversation history.", Targets: TargetTUI | TargetCLI, NeedsSession: true},
	{Name: "/fork", Summary: "fork the current chat", Usage: "/fork", Description: "Fork the current session.", Targets: TargetTUI | TargetCLI, NeedsSession: true, BlockedDuringTask: "Cannot fork a session while a task is running."},
	{Name: "/rewind", Summary: "choose a past message or rewind N turns", Usage: "/rewind [N | to N | preview [N]]", Description: "List turns, rewind N turns or return to before turn N with /rewind to N. Files stay unchanged.", Targets: TargetTUI | TargetCLI, NeedsSession: true, BlockedDuringTask: "Cannot rewind while a task is running."},
	{Name: "/status", Summary: "show session, model and token status", Usage: "/status", Description: "Show session, model, and token status.", Targets: TargetTUI | TargetCLI, AvailableDuringTask: true},
	{Name: "/shortcuts", Summary: "display keyboard shortcuts help", Targets: TargetTUI, AvailableDuringTask: true},
	{Name: "/thought", Summary: "toggle visibility of latest thinking/reasoning block", Targets: TargetTUI, AvailableDuringTask: true},
	{Name: "/help", Summary: "list all available slash commands", Usage: "/help", Description: "Show available commands.", Targets: TargetTUI | TargetCLI, AvailableDuringTask: true},
	{Name: "/exit", Summary: "exit the chat session", Usage: "/exit", Description: "Exit the chat.", Targets: TargetTUI | TargetCLI, BlockedDuringTask: "Interrupt the active task before exiting."},
}

// All returns every registered command in registry order. The slice is a copy so
// callers cannot mutate the registry.
func All() []Command {
	return slices.Clone(registry)
}

// For returns the commands listed for one frontend, in registry order.
func For(target Target) []Command {
	commands := make([]Command, 0, len(registry))
	for _, command := range registry {
		if command.In(target) {
			commands = append(commands, command)
		}
	}
	return commands
}

// Lookup finds the command a raw input line starts with. Leading spaces and case
// are ignored so "/Model" and "  /model gpt" both resolve.
func Lookup(text string) (Command, bool) {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return Command{}, false
	}
	return Find(fields[0])
}

// Find resolves one command token, ignoring case.
func Find(name string) (Command, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, command := range registry {
		if command.Name == name {
			return command, true
		}
	}
	return Command{}, false
}
