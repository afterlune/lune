package logcmd

import (
	"errors"
	"fmt"
	"strings"

	"github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/terminaltext"
)

type StopResult struct {
	Stopped  []string `json:"stopped"`
	Failures []string `json:"failures"`
}

func (r StopResult) Summary() string {
	n := len(r.Stopped) + len(r.Failures)
	if n == 0 {
		return "No active processes"
	}
	return fmt.Sprintf("Stopped %d of %d active commands", len(r.Stopped), n)
}

// Stop targets one snapshot. Newly started commands cannot join a batch.
func Stop(target string, commands []tool.CommandInfo, stop func(string) (tool.CommandOutput, error)) (StopResult, error) {
	result := StopResult{Stopped: []string{}, Failures: []string{}}
	if !strings.EqualFold(target, "all") {
		match, err := resolve(target, commands)
		if err != nil {
			return result, err
		}
		if !match.Status.Active() {
			return result, errors.New("command is no longer running")
		}
		commands = []tool.CommandInfo{match}
	}
	for _, cmd := range commands {
		if !cmd.Status.Active() {
			continue
		}
		out, err := stop(cmd.ID)
		if err != nil {
			result.Failures = append(result.Failures, fmt.Sprintf("[%s] %s", cmd.ID, terminaltext.Sanitize(err.Error())))
		} else if out.Command.Status != tool.CommandCancelled {
			result.Failures = append(result.Failures, fmt.Sprintf("[%s] status %s", cmd.ID, out.Command.Status))
		} else {
			result.Stopped = append(result.Stopped, cmd.ID)
		}
	}
	return result, nil
}
