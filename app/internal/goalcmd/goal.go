// Package goalcmd shares the goal command language and presentation across hosts.
package goalcmd

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/extensions/workflow/goals"
	"github.com/afterlune/lune/app/internal/terminaltext"
)

const Usage = "/goal [--tokens N] <objective> | edit <objective> | budget <N|off> | pause | resume | clear"

type Command struct {
	PermissionMode core.PermissionMode
	Action         string
	Objective      string
	Budget         *int64
}

type Runtime interface {
	GetGoal(context.Context) (*goals.Goal, error)
	CreateGoal(context.Context, goals.CreateOptions) (*goals.Goal, error)
	EditGoal(context.Context, string) (*goals.Goal, error)
	SetGoalBudget(context.Context, *int64) (*goals.Goal, error)
	PauseGoal(context.Context) (*goals.Goal, error)
	ResumeGoal(context.Context, ...goals.ResumeOptions) (*goals.Goal, error)
	ClearGoal(context.Context) error
}

type sessionAdapter struct {
	manager   *goals.Manager
	sessionID string
}

// SessionAdapter binds a goals.Manager to one sessionID as a Runtime.
func SessionAdapter(manager *goals.Manager, sessionID string) Runtime {
	return sessionAdapter{manager: manager, sessionID: sessionID}
}

func (a sessionAdapter) GetGoal(ctx context.Context) (*goals.Goal, error) {
	return a.manager.Get(ctx, a.sessionID)
}
func (a sessionAdapter) CreateGoal(ctx context.Context, opts goals.CreateOptions) (*goals.Goal, error) {
	return a.manager.Create(ctx, a.sessionID, opts)
}
func (a sessionAdapter) EditGoal(ctx context.Context, objective string) (*goals.Goal, error) {
	return a.manager.Edit(ctx, a.sessionID, objective)
}
func (a sessionAdapter) SetGoalBudget(ctx context.Context, budget *int64) (*goals.Goal, error) {
	return a.manager.SetBudget(ctx, a.sessionID, budget)
}
func (a sessionAdapter) PauseGoal(ctx context.Context) (*goals.Goal, error) {
	return a.manager.Pause(ctx, a.sessionID)
}
func (a sessionAdapter) ResumeGoal(ctx context.Context, opts ...goals.ResumeOptions) (*goals.Goal, error) {
	return a.manager.Resume(ctx, a.sessionID, opts...)
}
func (a sessionAdapter) ClearGoal(ctx context.Context) error {
	return a.manager.Clear(ctx, a.sessionID)
}

func IsCommand(line string) bool {
	fields := strings.Fields(line)
	return len(fields) > 0 && strings.EqualFold(fields[0], "/goal")
}

func split(text string) (string, string) {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return "", ""
	}
	return fields[0], strings.TrimSpace(text[len(fields[0]):])
}

func parseBudget(text string) (*int64, error) {
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil || n <= 0 {
		return nil, errors.New("token budget must be a positive integer")
	}
	return &n, nil
}

func Parse(line string) (Command, error) {
	if !IsCommand(line) {
		return Command{}, errors.New("expected /goal")
	}
	_, args := split(strings.TrimSpace(line))
	if args == "" {
		return Command{Action: "show"}, nil
	}
	first, rest := split(args)
	switch strings.ToLower(first) {
	case "pause", "resume", "clear":
		if rest != "" {
			return Command{}, fmt.Errorf("usage: /goal %s", first)
		}
		return Command{Action: strings.ToLower(first)}, nil
	case "edit":
		return Command{Action: "edit", Objective: rest}, nil
	case "budget":
		if rest == "off" {
			return Command{Action: "budget"}, nil
		}
		budget, err := parseBudget(rest)
		return Command{Action: "budget", Budget: budget}, err
	}
	command := Command{Action: "create"}
	if first == "--tokens" {
		n, tail := split(rest)
		budget, err := parseBudget(n)
		if err != nil {
			return Command{}, err
		}
		command.Budget, args = budget, tail
	}
	first, rest = split(args)
	if first == "--" {
		args = rest
	} else if strings.HasPrefix(first, "--") {
		return Command{}, fmt.Errorf("unknown goal option %q; use -- before literal text", first)
	}
	if strings.TrimSpace(args) == "" {
		return Command{}, errors.New("goal objective must not be empty")
	}
	command.Objective = args
	return command, nil
}

func (c Command) AllowedInPlan() bool {
	return c.Action == "show" || c.Action == "pause" || c.Action == "clear"
}

func Apply(ctx context.Context, runtime Runtime, command Command, noninteractive bool) (*goals.Goal, error) {
	switch command.Action {
	case "show":
		return runtime.GetGoal(ctx)
	case "create":
		return runtime.CreateGoal(ctx, goals.CreateOptions{PermissionMode: command.PermissionMode, Objective: command.Objective, TokenBudget: command.Budget, NoInteractiveDecisions: noninteractive})
	case "edit":
		return runtime.EditGoal(ctx, command.Objective)
	case "budget":
		return runtime.SetGoalBudget(ctx, command.Budget)
	case "pause":
		return runtime.PauseGoal(ctx)
	case "resume":
		return runtime.ResumeGoal(ctx, goals.ResumeOptions{PermissionMode: command.PermissionMode, NoInteractiveDecisions: noninteractive})
	case "clear":
		return nil, runtime.ClearGoal(ctx)
	default:
		return nil, errors.New("unknown goal action")
	}
}

func Summary(goal *goals.Goal) string {
	if goal == nil {
		return "No goal is set.\nUsage: " + Usage
	}
	budget := "unlimited"
	if goal.TokenBudget != nil {
		budget = strconv.FormatInt(*goal.TokenBudget, 10)
	}
	estimate := ""
	if goal.Estimated {
		estimate = " (includes estimates)"
	}
	text := fmt.Sprintf("Goal: %s\nObjective: %s\nTokens: %d / %s%s (uncached input + output); cached input: %d\nRunning time: %s", goal.Status, goal.Objective, goal.TokensUsed, budget, estimate, goal.CachedTokens, (time.Duration(goal.RunMilliseconds) * time.Millisecond).Round(time.Second))
	if goal.StopReason != "" {
		text += "\n" + goal.StopReason
	}
	return terminaltext.Sanitize(text)
}
