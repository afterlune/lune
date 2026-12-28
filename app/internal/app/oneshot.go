package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/afterlune/lune/app/extensions/mcp"
	workflowplan "github.com/afterlune/lune/app/extensions/workflow/plan"
	"github.com/afterlune/lune/app/internal/assistanttext"
	"github.com/afterlune/lune/app/internal/filemention"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/mcpnotice"
	"github.com/afterlune/lune/app/internal/settings"
	"github.com/afterlune/lune/app/internal/terminaltext"
)

// RunOneShot executes a single prompt non-interactively, streaming events to stdout/stderr.
func RunOneShot(client *core.Core, prompt string, flags CLIFlags, stdout, stderr io.Writer) error {
	ctx := context.Background()

	sessionID, err := resolveSessionID(ctx, client, flags.SessionID, flags.ModelProfile)
	if err != nil {
		return err
	}

	// Apply model profile if provided
	if flags.SessionID != "" && flags.ModelProfile != "" {
		if err := applyOneShotModelProfile(ctx, client, sessionID, flags.ModelProfile); err != nil {
			return fmt.Errorf("set model profile: %w", err)
		}
	}
	if err := settings.ApplyTerminalDefaults(ctx, client, sessionID); err != nil {
		return fmt.Errorf("set default reasoning effort: %w", err)
	}

	// A launch override applies to one new execution. Never let an old
	// full-access preference elevate an unattended run by default.
	limit := flags.PermissionMode
	if limit == "" {
		limit = core.PermissionWorkspace
	}

	// Only admission of this new turn may start a drain. An unattended
	// prompt must not take over earlier work with a different authority.
	runtime, err := client.OpenSessionRuntimeReadOnly(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("open session runtime: %w", err)
	}
	defer runtime.Close(context.Background())

	streamCtx, stopStream := context.WithCancel(ctx)
	defer stopStream()

	cursor, err := runtime.LatestRuntimeEventCursor(ctx)
	if err != nil {
		return fmt.Errorf("read event boundary: %w", err)
	}
	events, err := runtime.SubscribeEvents(streamCtx, cursor)
	if err != nil {
		return fmt.Errorf("subscribe events: %w", err)
	}

	_, augmented := filemention.Expand(prompt, client.Workspace())
	input, err := core.ParseTaskInput(augmented)
	if err != nil {
		return fmt.Errorf("parse prompt input: %w", err)
	}

	turnReq := core.TurnRequest{
		Input:                  input,
		PermissionMode:         flags.PermissionMode,
		PermissionLimit:        limit,
		Extensions:             workflowplan.TurnExtensions(flags.PlanMode),
		NoInteractiveDecisions: true,
	}

	submission, err := runtime.SubmitTurn(ctx, turnReq, core.StartIfIdle)
	if err != nil {
		if errors.Is(err, core.ErrTaskPaused) {
			return oneShotPausedTaskError(sessionID)
		}
		return fmt.Errorf("submit task: %w", err)
	}

	return awaitOneShotTurn(ctx, runtime, sessionID, submission.ExecutionID, events, stopStream, stdout, stderr)
}

// Keep the completion loop independent of session setup so event/result races
// and slow output can be exercised deterministically.
type oneShotTurnRuntime interface {
	WaitTurn(context.Context, string) (core.TurnResult, error)
	Interrupt(context.Context, string) (bool, error)
}

func awaitOneShotTurn(ctx context.Context, runtime oneShotTurnRuntime, sessionID, executionID string, events <-chan core.Event, stopStream context.CancelFunc, stdout, stderr io.Writer) error {
	waitCtx, cancelWait := context.WithCancel(ctx)
	defer cancelWait()
	type waitResult struct {
		result core.TurnResult
		err    error
	}
	done := make(chan waitResult, 1)
	go func() {
		res, err := runtime.WaitTurn(waitCtx, executionID)
		done <- waitResult{res, err}
	}()
	writeText := func(text string) error {
		n, err := io.WriteString(stdout, text)
		if err == nil && n != len(text) {
			return io.ErrShortWrite
		}
		return err
	}
	const streamFlushInterval = 33 * time.Millisecond
	const streamFlushBytes = 4 * 1024
	var pendingText strings.Builder
	var flushTimer *time.Timer
	var flushTimerC <-chan time.Time
	stopFlushTimer := func() {
		if flushTimer == nil {
			flushTimerC = nil
			return
		}
		if !flushTimer.Stop() {
			select {
			case <-flushTimer.C:
			default:
			}
		}
		flushTimerC = nil
	}
	flushPending := func() error {
		stopFlushTimer()
		if pendingText.Len() == 0 {
			return nil
		}
		text := pendingText.String()
		pendingText.Reset()
		return writeText(text)
	}
	queueStreamText := func(text string, first bool) error {
		if first {
			return writeText(text)
		}
		pendingText.WriteString(text)
		if pendingText.Len() >= streamFlushBytes {
			return flushPending()
		}
		if flushTimerC == nil {
			if flushTimer == nil {
				flushTimer = time.NewTimer(streamFlushInterval)
			} else {
				flushTimer.Reset(streamFlushInterval)
			}
			flushTimerC = flushTimer.C
		}
		return nil
	}
	abort := func(err error) error {
		flushErr := flushPending()
		// Release blocked stream producers before joining the interrupted turn.
		stopStream()
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, interruptErr := runtime.Interrupt(cleanupCtx, executionID)
		_, cleanupErr := runtime.WaitTurn(cleanupCtx, executionID)
		return errors.Join(err, flushErr, interruptErr, cleanupErr)
	}
	var result core.TurnResult
	var streamedText strings.Builder
	var streamRequestID string
	haveResult, finished, streamed, endsWithNewline := false, false, false, false
	for !haveResult || !finished {
		select {
		case <-flushTimerC:
			flushTimerC = nil
			if err := flushPending(); err != nil {
				return abort(fmt.Errorf("write task output: %w", err))
			}
		case res := <-done:
			if res.err != nil {
				return abort(res.err)
			}
			result, haveResult, done = res.result, true, nil
		case event, ok := <-events:
			if !ok {
				if !finished {
					return abort(errors.New("runtime event stream closed before task completion"))
				}
				events = nil
				continue
			}
			if event.ExecutionID != "" && event.ExecutionID != executionID {
				continue
			}
			if event.Kind != core.EventModelStream {
				if err := flushPending(); err != nil {
					return abort(fmt.Errorf("write task output: %w", err))
				}
			}
			var writeErr error
			switch event.Kind {
			case core.EventRuntimeStreamFailed:
				return abort(fmt.Errorf("runtime event stream failed: %s", event.Err))
			case core.EventTaskFinished:
				if event.ExecutionID == executionID {
					finished = true
				}
			case core.EventModelStream:
				if !oneShotAssistantDelta(event) {
					continue
				}
				if requestID := event.Stream.RequestID; requestID != "" && requestID != streamRequestID {
					streamRequestID = requestID
					streamedText.Reset()
				}
				delta := terminaltext.Sanitize(event.Stream.Delta)
				if delta != "" {
					writeErr = queueStreamText(delta, !streamed)
					streamedText.WriteString(delta)
					streamed, endsWithNewline = true, strings.HasSuffix(delta, "\n")
				}
			case core.EventToolStarted:
				if !strings.EqualFold(event.Tool.Name, "select_tool_category") {
					_, writeErr = fmt.Fprintf(stderr, "• Running %s...\n", terminaltext.Sanitize(event.Tool.Name))
				}
			case core.EventToolFinished:
				if !strings.EqualFold(event.Tool.Name, "select_tool_category") {
					status := "done"
					if event.Tool.Outcome != "" && event.Tool.Outcome != "succeeded" && event.Tool.Outcome != "failed" {
						status = event.Tool.Outcome
					} else if event.ToolFailed() {
						status = "failed"
						if event.CommandExitCode != nil && *event.CommandExitCode != 0 {
							status = fmt.Sprintf("failed, exit %d", *event.CommandExitCode)
						}
					} else if event.CommandStatus.Active() {
						status = string(event.CommandStatus)
					}
					_, writeErr = fmt.Fprintf(stderr, "• %s (%s)\n", terminaltext.Sanitize(event.Tool.Name), status)
				}
			case core.EventExtension:
				if event.Extension != nil {
					if change, ok := mcp.DecodeOverrideChange(event.Extension.Extension, event.Extension.Type, event.Extension.Payload); ok {
						if message := mcpnotice.Format(change); message != "" {
							_, writeErr = fmt.Fprintln(stderr, message)
						}
					}
				}
			case core.EventApprovalRequired:
				if event.Approval != nil {
					_, writeErr = fmt.Fprintf(stderr, "warning: tool approval required for %s in non-interactive mode; if the task pauses, reopen it with `lune --session %s --cli` and send a follow-up message\n", terminaltext.Sanitize(event.Approval.Tool), terminaltext.Sanitize(sessionID))
				}
			}
			if writeErr != nil {
				return abort(fmt.Errorf("write task output: %w", writeErr))
			}
		case <-ctx.Done():
			return abort(ctx.Err())
		}
	}
	if err := flushPending(); err != nil {
		return fmt.Errorf("write task output: %w", err)
	}
	if result.Status == core.TaskPaused {
		return oneShotPausedTaskError(sessionID)
	}
	if result.Status == core.TaskFailed {
		if result.ModelFailure != nil {
			return fmt.Errorf("task execution failed: %s (code=%s)", result.ModelFailure.Category, result.ModelFailure.Code)
		}
		return errors.New("task execution failed")
	}
	if result.Status != core.TaskCompleted {
		return fmt.Errorf("task ended with status %s", result.Status)
	}
	if len(result.Response) > 0 {
		text, err := coreExtractText(result.Response)
		if err != nil {
			return err
		}
		text = terminaltext.Sanitize(text)
		if text != "" && !streamed {
			return writeText(text + "\n")
		}
		// Core's live deltas are best effort. Complete a streamed prefix from the
		// authoritative response, or print the full answer if a gap cannot be
		// repaired in output that has already been written.
		if text != "" && !strings.HasSuffix(streamedText.String(), text) {
			if strings.HasPrefix(text, streamedText.String()) {
				if err := writeText(text[streamedText.Len():]); err != nil {
					return err
				}
			} else {
				if _, err := fmt.Fprintln(stderr, "warning: streamed output was incomplete; the complete answer follows."); err != nil {
					return err
				}
				if err := writeText("\n" + text); err != nil {
					return err
				}
			}
			endsWithNewline = strings.HasSuffix(text, "\n")
		}
	}
	if streamed && !endsWithNewline {
		return writeText("\n")
	}
	return nil
}

func oneShotAssistantDelta(event core.Event) bool {
	if event.Stream == nil || event.Stream.Type != "text_delta" || event.Stream.Delta == "" {
		return false
	}
	agent := strings.TrimSpace(event.AgentID)
	purpose := strings.TrimSpace(event.Stream.Purpose)
	return (agent == "" || agent == "lead") && (purpose == "" || purpose == string(core.UsagePurposeMain))
}

func oneShotPausedTaskError(sessionID string) error {
	return fmt.Errorf("task paused for approval or a decision in session %s; reopen it with `lune --session %s --cli` and send a follow-up message to start a new turn", sessionID, sessionID)
}

func applyOneShotModelProfile(ctx context.Context, client *core.Core, sessionID, profile string) error {
	_, err := settings.ApplyModelProfile(ctx, client, sessionID, profile)
	return err
}

func resolveSessionID(ctx context.Context, client *core.Core, requestedID, profile string) (string, error) {
	if requestedID == "" {
		saved, err := client.CreateSessionWithSettings(ctx, json.RawMessage("null"), core.SessionSettings{ModelProfile: profile, ReasoningEffort: settings.DefaultReasoningEffort})
		if err != nil {
			return "", fmt.Errorf("create session: %w", err)
		}
		return saved.ID, nil
	}
	if s, err := client.GetSession(ctx, requestedID); err == nil {
		return s.ID, nil
	}
	sessions, err := client.ListSessions(ctx, 100, false)
	if err != nil {
		return "", fmt.Errorf("list sessions: %w", err)
	}
	var matches []core.Session
	for _, s := range sessions {
		if strings.HasPrefix(strings.ToLower(s.ID), strings.ToLower(requestedID)) {
			matches = append(matches, s)
		}
	}
	if len(matches) == 0 {
		return "", fmt.Errorf("session not found: %q", requestedID)
	}
	if len(matches) > 1 {
		return "", fmt.Errorf("session prefix %q is ambiguous (%d matches)", requestedID, len(matches))
	}
	return matches[0].ID, nil
}

func coreExtractText(response json.RawMessage) (string, error) {
	text, err := assistanttext.Extract(response)
	if err != nil {
		return "", fmt.Errorf("decode response output: %w", err)
	}
	return text, nil
}
