package cli

import (
	"context"
	"errors"
	"fmt"
	"io"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/extensions/workflow/goals"
	"github.com/afterlune/lune/app/internal/goalcmd"
)

type cliGoalEvents interface {
	cliRuntime
	SubscribeEventsWithReplayComplete(context.Context, int64) (<-chan core.Event, error)
}

func handleCoreCLIGoal(manager goalcmd.Runtime, runtime cliRuntime, workspace string, command goalcmd.Command, watchKeys keyEventWatcher, stdout, stderr io.Writer) error {
	if manager == nil {
		fmt.Fprintln(stderr, "Goal management is unavailable.")
		return nil
	}
	evRuntime, ok := runtime.(cliGoalEvents)
	if !ok && (command.Action == "create" || command.Action == "resume") {
		fmt.Fprintln(stderr, "Goal management is unavailable.")
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if command.Action != "create" && command.Action != "resume" {
		if command.Action == "edit" && command.Objective == "" {
			fmt.Fprintln(stderr, "Usage: /goal edit <objective>")
			return nil
		}
		goal, err := goalcmd.Apply(ctx, manager, command, watchKeys == nil)
		if err != nil {
			fmt.Fprintln(stderr, "error: goal:", err)
			return nil
		}
		if command.Action == "clear" {
			_, err = fmt.Fprintln(stdout, "Goal cleared.")
		} else {
			_, err = fmt.Fprintln(stdout, goalcmd.Summary(goal))
		}
		return err
	}
	// Subscribe before starting work and discard only the completed historical
	// replay, so resume does not print results from previous goal turns again.
	events, err := evRuntime.SubscribeEventsWithReplayComplete(ctx, 0)
	if err != nil {
		return err
	}
	for {
		event, ok := <-events
		if !ok {
			return errors.New("goal event stream closed during replay")
		}
		if event.Kind == core.EventRuntimeStreamFailed {
			return fmt.Errorf("goal event replay: %s", event.Err)
		}
		if event.Kind == core.EventRuntimeReplayComplete {
			break
		}
	}
	var keys <-chan cliInputEvent
	if watchKeys != nil {
		var stop func()
		keys, stop, err = watchKeys()
		if stop != nil {
			defer stop()
		}
		if err != nil {
			fmt.Fprintln(stderr, "warning: keyboard input unavailable:", err)
			keys = nil
		}
	}
	goal, err := goalcmd.Apply(ctx, manager, command, keys == nil)
	if err != nil {
		fmt.Fprintln(stderr, "error: goal:", err)
		return nil
	}
	_, _ = fmt.Fprintln(stdout, goalcmd.Summary(goal))
	for {
		select {
		case key, ok := <-keys:
			if !ok {
				keys = nil
				continue
			}
			if key.escape {
				paused, pauseErr := manager.PauseGoal(ctx)
				if pauseErr != nil {
					return pauseErr
				}
				_, err = fmt.Fprintln(stdout, goalcmd.Summary(paused)+"\nUse /goal resume to continue.")
				return err
			}
		case event, ok := <-events:
			if !ok {
				return errors.New("goal event stream closed")
			}
			if event.Kind == core.EventRuntimeStreamFailed {
				return fmt.Errorf("goal event stream: %s", event.Err)
			}
			if event.Kind != core.EventTaskStarted {
				continue
			}
			result, callErr, interrupted := awaitCoreExecution(ctx, runtime, workspace, event.ExecutionID, events, keys, stderr)
			if err := printCoreTaskResult(stdout, stderr, result.Response, callErr, interrupted); err != nil {
				return err
			}
			current, err := manager.GetGoal(ctx)
			if err != nil {
				return err
			}
			if current == nil || current.ID != goal.ID {
				return nil
			}
			// A fast follow-up turn may have updated the goal before this reader
			// printed the previous result. Consume its start event and answer too.
			if current.Status != goals.StatusActive && result.Status == core.TaskCompleted && !interrupted {
				state, err := runtime.State(ctx)
				if err != nil {
					return err
				}
				if state.Task.ExecutionID != "" && state.Task.ExecutionID != event.ExecutionID {
					continue
				}
			}
			if current.Status != goals.StatusActive || result.Status == core.TaskPaused || interrupted {
				_, err = fmt.Fprintln(stdout, goalcmd.Summary(current))
				if result.Status == core.TaskPaused {
					_, _ = fmt.Fprintln(stdout, "Resolve pending decisions, then use /goal resume to continue.")
				}
				return err
			}
		}
	}
}
