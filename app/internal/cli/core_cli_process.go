package cli

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/logcmd"
)

func formatDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	m := int(d.Minutes())
	s := int(d.Seconds()) % 60
	return fmt.Sprintf("%dm %ds", m, s)
}

func handleCoreCLIPS(runtime cliRuntime, stdout, stderr io.Writer) {
	if runtime == nil {
		fmt.Fprintln(stderr, "error: runtime unavailable")
		return
	}
	ctx := context.Background()
	commands, err := runtime.ListCommands(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "error: list processes: %v\n", err)
		return
	}
	if len(commands) == 0 {
		fmt.Fprintln(stdout, "No session commands")
		return
	}
	fmt.Fprintf(stdout, "Session Commands (%d):\n", len(commands))
	labels := logcmd.DisplayIDs(commands)
	for _, cmd := range commands {
		shortID := labels[cmd.ID]
		statusStr := string(cmd.Status)
		if cmd.Background {
			statusStr += " [session service]"
		}
		timeInfo := ""
		if !cmd.FinishedAt.IsZero() {
			timeInfo = fmt.Sprintf(" (duration %s)", formatDuration(cmd.FinishedAt.Sub(cmd.StartedAt)))
		} else if !cmd.StartedAt.IsZero() {
			timeInfo = fmt.Sprintf(" (started %s ago)", formatDuration(time.Since(cmd.StartedAt)))
		}
		exitStr := ""
		if cmd.ExitCode != nil {
			exitStr = fmt.Sprintf(" (exit %d)", *cmd.ExitCode)
		}
		fmt.Fprintf(stdout, "  [%s] %-12s %s%s%s\n", shortID, statusStr, cleanCLIInlineText(cmd.Command), exitStr, timeInfo)
	}
	fmt.Fprintln(stdout, "\nUse '/stop-cmd <id|all>' to terminate, '/logs <id>' to inspect output.")
}

func handleTaskControl(ctx context.Context, runtime cliRuntime, name string, args []string, stdout, stderr io.Writer) {
	if name == "/stop" && len(args) > 0 {
		fmt.Fprintln(stderr, "Usage: /stop (task) or /stop-cmd <id|all> (commands)")
		return
	}
	if len(args) > 1 || len(args) == 1 && args[0] != "all" {
		fmt.Fprintln(stderr, "Usage: /cancel-queue [all]")
		return
	}
	if runtime == nil {
		fmt.Fprintln(stderr, "No active session")
		return
	}
	state, err := runtime.State(ctx)
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return
	}
	if name == "/stop" {
		if state.Task.Status != core.TaskRunning {
			fmt.Fprintln(stdout, "No running task")
			return
		}
		accepted, err := runtime.PauseRunning(ctx, state.Task.ExecutionID)
		if err != nil {
			fmt.Fprintln(stderr, "error:", err)
		} else if accepted {
			fmt.Fprintln(stdout, "Task pause requested")
		} else {
			fmt.Fprintln(stdout, "Task could not be paused")
		}
		return
	}
	var ids []string
	for _, q := range state.Queue {
		if q.Status == "queued" && !q.Resuming {
			ids = append(ids, q.ExecutionID)
		}
	}
	if len(ids) == 0 {
		fmt.Fprintln(stdout, "No queued tasks")
		return
	}
	if len(args) == 0 {
		ids = ids[len(ids)-1:]
	}
	cancelled, err := runtime.CancelWaitingTurns(ctx, ids)
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return
	}
	fmt.Fprintf(stdout, "Cancelled %d queued tasks\n", len(cancelled))
}

func handleCoreCLIStop(runtime cliRuntime, line string, stdout, stderr io.Writer) {
	parts := strings.Fields(line)
	if len(parts) != 2 {
		fmt.Fprintln(stderr, "Usage: /stop-cmd <id|prefix|all>")
		return
	}
	if runtime == nil {
		fmt.Fprintln(stderr, "error: runtime unavailable")
		return
	}
	ctx := context.Background()
	list, err := runtime.ListCommands(ctx)
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return
	}
	result, err := logcmd.Stop(parts[1], list, func(id string) (core.CommandOutput, error) { return runtime.StopCommand(ctx, id) })
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return
	}
	fmt.Fprintln(stdout, result.Summary())
	for _, failure := range result.Failures {
		fmt.Fprintln(stderr, "error:", failure)
	}
}

func handleCoreCLILogs(runtime cliRuntime, line string, stdout, stderr io.Writer) {
	if runtime == nil {
		fmt.Fprintln(stderr, "error: runtime unavailable")
		return
	}
	ctx := context.Background()
	commands, err := runtime.ListCommands(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "error: list processes: %v\n", err)
		return
	}
	v, err := logcmd.Read(strings.Fields(line)[1:], commands, func(id string, opts core.CommandReadOptions) (core.CommandOutput, error) {
		return runtime.ReadCommand(ctx, id, opts)
	})
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return
	}
	fmt.Fprintf(stdout, "Logs for [%s] (%s, %s)\n", v.ID, cleanCLIInlineText(v.Command.Command), v.Command.Status)
	if v.Text == "" {
		fmt.Fprintln(stdout, "(no output)")
	} else {
		fmt.Fprintln(stdout, strings.TrimSuffix(v.Text, "\n"))
	}
	if v.Note != "" {
		fmt.Fprintln(stdout, v.Note)
	}
}
