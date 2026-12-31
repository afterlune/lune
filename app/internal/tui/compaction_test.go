package tui

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/charmbracelet/x/ansi"
)

func lastEntryText(m *tuiModel) string {
	if len(m.entries) == 0 {
		return ""
	}
	return m.entries[len(m.entries)-1].Text
}

func TestCompactDoneMessages(t *testing.T) {
	t.Run("compacted", func(t *testing.T) {
		m := newTUIModel(nil, nil, "session-compact")
		m.usage.estimatedInputTokens = 621_000
		m.usage.lastInputTokens = 700_000
		m.usage.lastCachedTokens = 500_000
		m.usage.compacting = true
		m.Update(compactDoneMsg{result: core.CompactionResult{Strategy: "summary", Turns: 3, Before: 621_000, After: 92_000, Compacted: true}, sessionID: "session-compact"})

		if m.usage.compacting {
			t.Fatalf("compaction result must clear the in-progress state")
		}
		if m.usage.lastInputTokens != 0 || m.usage.lastCachedTokens != 0 || m.usage.estimatedInputTokens != 92_000 {
			t.Fatalf("stale context metrics survived compaction: last=%d cached=%d estimated=%d",
				m.usage.lastInputTokens, m.usage.lastCachedTokens, m.usage.estimatedInputTokens)
		}
		if got := lastEntryText(m); got != "Context compacted · 621k → 92k · Local" {
			t.Fatalf("compacted message = %q", got)
		}
	})

	t.Run("manual result reports local compaction token counts", func(t *testing.T) {
		m := newTUIModel(nil, nil, "session-compact")
		m.Update(compactDoneMsg{result: core.CompactionResult{Strategy: "prune", Turns: 2, Before: 621_000, After: 92_000, Compacted: true}, sessionID: "session-compact"})
		got := lastEntryText(m)
		if !strings.Contains(got, "621k") || !strings.Contains(got, "92k") {
			t.Fatalf("pruned local compaction message = %q", got)
		}
	})

	t.Run("fallback result identifies the fallback", func(t *testing.T) {
		m := newTUIModel(nil, nil, "session-compact")
		m.Update(compactDoneMsg{result: core.CompactionResult{
			Strategy: "summary", Turns: 1, Before: 2400, After: 900, Fallback: "above_target",
			FallbackReason: "standalone endpoint unsupported", Compacted: true,
		}, sessionID: "session-compact"})
		got := lastEntryText(m)
		if !strings.HasSuffix(got, " !") {
			t.Fatalf("fallback message must end with a marker: %q", got)
		}
		if strings.Contains(got, "standalone endpoint unsupported") {
			t.Fatalf("fallback reason must stay out of the transcript: %q", got)
		}
	})

	t.Run("fallback result keeps the server and local reasons", func(t *testing.T) {
		m := newTUIModel(nil, nil, "session-compact")
		m.Update(compactDoneMsg{result: core.CompactionResult{
			Strategy: "summary", Turns: 1, Before: 104000, After: 73249, Fallback: "above_target",
			FallbackReason: "provider compaction is unsupported; context remains above the 51875-token target after 2 summary passes (73249 tokens)",
			Compacted:      true,
		}, sessionID: "session-compact"})
		got := lastEntryText(m)
		if !strings.Contains(got, "provider compaction is unsupported") || !strings.Contains(got, "above the 51875-token target") {
			if !strings.HasSuffix(got, " !") || strings.Contains(got, "provider compaction is unsupported") {
				t.Fatalf("fallback message must be silent about causes: %q", got)
			}
		}
	})

	t.Run("nothing to compact", func(t *testing.T) {
		m := newTUIModel(nil, nil, "session-compact")
		m.usage.estimatedInputTokens = 621_000
		m.usage.compacting = true
		m.Update(compactDoneMsg{sessionID: "session-compact"})

		if m.usage.compacting {
			t.Fatalf("an empty compaction must not change the footer state")
		}
		if m.usage.estimatedInputTokens != 621_000 {
			t.Fatalf("empty compaction changed the estimate: %d", m.usage.estimatedInputTokens)
		}
		if got := lastEntryText(m); got != "Nothing to compact" {
			t.Fatalf("empty message = %q", got)
		}
	})

	t.Run("failed", func(t *testing.T) {
		m := newTUIModel(nil, nil, "session-compact")
		m.usage.compacting = true
		m.usage.lastInputTokens, m.usage.lastCachedTokens, m.usage.estimatedInputTokens = 70000, 60000, 65000
		m.Update(compactDoneMsg{err: errString("model returned an empty summary: private text"), sessionID: "session-compact"})

		if m.usage.compacting || m.usage.lastInputTokens != 70000 || m.usage.lastCachedTokens != 60000 || m.usage.estimatedInputTokens != 65000 {
			t.Fatalf("failed compaction must not fake a compacted footer")
		}
		if got := lastEntryText(m); got != "Compact failed: model returned an empty summary." {
			t.Fatalf("failure marker = %q", got)
		}
	})

	t.Run("stale session", func(t *testing.T) {
		m := newTUIModel(nil, nil, "session-b")
		m.Update(compactDoneMsg{result: core.CompactionResult{Turns: 2, Compacted: true}, sessionID: "session-a"})
		if len(m.entries) != 0 {
			t.Fatalf("result from another session must be ignored: %+v", m.entries)
		}
	})
}

type errString string

func (e errString) Error() string { return string(e) }

func TestCompactCommandStartsAndGuards(t *testing.T) {
	m := newTUIModel(nil, nil, "session-command")
	m.width, m.height = 90, 24
	_, cmd := m.handleSlashCommand("/compact")
	if cmd == nil || !m.usage.compacting || m.usage.compactionStartedAt.IsZero() {
		t.Fatalf("compact command did not start: compacting=%t started=%v cmd=%v", m.usage.compacting, m.usage.compactionStartedAt, cmd)
	}
	if got := m.currentWorkingLine(80); !strings.Contains(got, "Compacting context (0s)") {
		t.Fatalf("start message = %q", got)
	}

	_, _ = m.handleSlashCommand("/compact")
	if got := lastEntryText(m); got != "Already compacting" {
		t.Fatalf("re-entry message = %q", got)
	}

	mod, _ := m.submitTurn("hello")
	m = mod.(*tuiModel)
	if m.run.processing {
		t.Fatalf("submitting during compaction must be refused")
	}
	if got := lastEntryText(m); got != "Wait for compaction" {
		t.Fatalf("submit guard message = %q", got)
	}
}

func TestCompactEscDoesNotCancelOrRecallHistory(t *testing.T) {
	m := newTUIModel(nil, nil, "session-esc")
	m.input.history = []string{"previous prompt"}
	m.input.historyIndex = len(m.input.history)
	m.usage.compacting = true

	m.handleKeyPress(tea.KeyPressMsg{Code: tea.KeyEsc})

	if got := m.input.composer.Value(); got != "" {
		t.Fatalf("esc recalled history during compaction: %q", got)
	}
	if !m.usage.compacting {
		t.Fatalf("esc must not pretend to cancel compaction")
	}
}

func TestCompactionFooterStates(t *testing.T) {
	m := newTUIModel(nil, nil, "session-footer")
	m.usage.contextWindow = 1_000_000
	m.usage.estimatedInputTokens = 621_000

	m.usage.compacting = true
	if got := formatContextAndTokenSummary(m, 0); !strings.Contains(got, "Compacting · 1M window") {
		t.Fatalf("compacting footer = %q", got)
	}

	m.usage.compacting = false
	m.usage.estimatedInputTokens = 92_000
	if got := formatContextAndTokenSummary(m, 0); !strings.Contains(got, "Context: 92k/1M (9.2%)") {
		t.Fatalf("compacted footer = %q", got)
	}

	mod, _ := m.processRuntimeEventNoRefresh(usageFixture(core.UsageTotals{Requests: 1, Input: 92000, Output: 0, Cached: 0}, core.Event{
		Kind:                 core.EventUsage,
		AgentID:              "lead",
		UsagePurpose:         core.UsagePurposeMain,
		Usage:                core.Usage{InputTokens: 92_000},
		EstimatedInputTokens: 92_000,
		ContextWindow:        1_000_000,
	}))
	m = mod.(*tuiModel)

	if got := formatContextAndTokenSummary(m, 0); !strings.Contains(got, "Context: 92k/1M (9.2%)") {
		t.Fatalf("recovered footer = %q", got)
	}
}

func emitCompaction(m *tuiModel, details core.ContextCompactionDetails) {
	m.handleCompactionEvent(core.Event{Compaction: &details})
}

func TestCompactionAutoNotices(t *testing.T) {
	t.Run("started", func(t *testing.T) {
		m := newTUIModel(nil, nil, "session-auto")
		emitCompaction(m, core.ContextCompactionDetails{Stage: "started", Backend: "local", Threshold: 600_000})
		if !m.usage.compacting {
			t.Fatalf("started compaction must mark the model as compacting")
		}
		if got := m.ensureAgentMetrics("lead").Activity; got != "Compacting" {
			t.Fatalf("lead activity = %q", got)
		}
	})

	t.Run("completed local", func(t *testing.T) {
		m := newTUIModel(nil, nil, "session-auto")
		m.usage.compacting = true
		m.usage.lastInputTokens = 700_000
		emitCompaction(m, core.ContextCompactionDetails{
			Stage: "completed", Backend: "local", BeforeTokens: 621_000, AfterTokens: 92_000,
		})
		if m.usage.compacting || m.usage.lastInputTokens != 0 || m.usage.estimatedInputTokens != 92_000 {
			t.Fatalf("completed compaction metrics: compacting=%t last=%d estimated=%d",
				m.usage.compacting, m.usage.lastInputTokens, m.usage.estimatedInputTokens)
		}
		if got := lastEntryText(m); got != "Context compacted · 621k → 92k · Local" {
			t.Fatalf("completed message = %q", got)
		}
	})

	t.Run("completed server", func(t *testing.T) {
		m := newTUIModel(nil, nil, "session-auto")
		emitCompaction(m, core.ContextCompactionDetails{Stage: "completed", Backend: "server", BeforeTokens: 621_000})
		if got := lastEntryText(m); got != "Context compacted · Server · 621k before" {
			t.Fatalf("server message = %q", got)
		}
	})

	t.Run("manual event updates state without duplicate notice", func(t *testing.T) {
		m := newTUIModel(nil, nil, "session-auto")
		m.usage.compacting = true
		emitCompaction(m, core.ContextCompactionDetails{
			Stage: "completed", Backend: "server", Reason: "manual", BeforeTokens: 621_000, AfterTokens: 92_000,
		})
		if m.usage.compacting {
			t.Fatal("manual completion event left compaction active")
		}
		if len(m.entries) != 0 {
			t.Fatalf("manual event duplicated the command result notice: %#v", m.entries)
		}
	})

	t.Run("fallback", func(t *testing.T) {
		m := newTUIModel(nil, nil, "session-auto")
		m.usage.compacting = true
		emitCompaction(m, core.ContextCompactionDetails{Stage: "fallback", Backend: "server", Threshold: 600_000})
		if m.usage.compacting {
			t.Fatalf("fallback must clear the compacting state")
		}
		if got := lastEntryText(m); got != "Provider compaction unavailable · Using local summary" {
			t.Fatalf("fallback marker = %q", got)
		}
	})

	t.Run("local fallback waits for completion", func(t *testing.T) {
		m := newTUIModel(nil, nil, "session-auto")
		emitCompaction(m, core.ContextCompactionDetails{
			Stage: "fallback", Backend: "local", Err: "local compaction reached 73k tokens, above the 51k-token target",
		})
		if got := lastEntryText(m); got != "" {
			t.Fatalf("local fallback marker = %q", got)
		}
	})

	t.Run("skipped", func(t *testing.T) {
		m := newTUIModel(nil, nil, "session-auto")
		emitCompaction(m, core.ContextCompactionDetails{Stage: "skipped", Backend: "local", Err: "contextWindow is unset"})
		if got := lastEntryText(m); got != "" {
			t.Fatalf("skipped compaction must stay silent, got %q", got)
		}
	})

	t.Run("failed", func(t *testing.T) {
		m := newTUIModel(nil, nil, "session-auto")
		m.usage.compacting = true
		emitCompaction(m, core.ContextCompactionDetails{Stage: "failed", Backend: "local", Err: "summary model failed"})
		if m.usage.compacting {
			t.Fatalf("failed compaction must clear the compacting state")
		}
		if got := lastEntryText(m); got != "Compact failed: could not compact this session." {
			t.Fatalf("failed marker = %q", got)
		}
	})
}

func TestCompactionTitleAndPill(t *testing.T) {
	m := newTUIModel(nil, nil, "session-title")
	m.usage.compacting = true
	now := time.Now()
	m.sessionTitle = "Review"
	m.workspace = ""
	m.usage.compactionStartedAt = now.Add(-3 * time.Second)
	if got := scrollPillText(m); !strings.HasPrefix(got, "Compacting 3s · ") {
		t.Fatalf("scroll pill = %q", got)
	}
	m.run.processing = true
	m.run.taskStartedAt = now.Add(-time.Minute)
	if got := m.desiredTerminalTitle().at(now); got != "↻ 00:03 · Review" {
		t.Fatalf("compaction should take priority: %q", got)
	}
	m.usage.compacting = false
	if got := m.desiredTerminalTitle().at(now); got != "⠋ 01:00 · Review" {
		t.Fatalf("task clock did not resume: %q", got)
	}
}

func TestCompactionSettingsLabel(t *testing.T) {
	client := newLazySessionTestCore(t)
	m := newTUIModel(client, nil, "")
	m.usage.contextWindow = 1_000_000

	label := m.compactionSettingsLabel()
	if label == "" || !strings.HasPrefix(label, "on at ") {
		t.Fatalf("settings label = %q", label)
	}
	if !strings.Contains(label, "tokens)") {
		t.Fatalf("settings label misses the threshold: %q", label)
	}
}

func TestResetSessionStateClearsCompaction(t *testing.T) {
	m := newTUIModel(nil, nil, "session-reset")
	m.usage.compacting = true
	m.usage.compactionStartedAt = time.Now()

	m.resetSessionState()

	if m.usage.compacting || !m.usage.compactionStartedAt.IsZero() {
		t.Fatalf("session reset kept compaction state")
	}
}

func TestInterruptDuringCompactingRunningTaskWithCtrlC(t *testing.T) {
	m := newTUIModel(nil, nil, "session-interrupt")
	m.run.processing = true
	m.run.runningExecution = "exec-test-1"
	m.run.thinking = true
	m.usage.compacting = true
	m.usage.compactionStartedAt = time.Now()

	mod, cmd := m.handleKeyPress(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	m = mod.(*tuiModel)

	if m.run.processing {
		t.Fatalf("Ctrl+C must interrupt running task even when compacting was true")
	}
	if m.run.thinking {
		t.Fatalf("thinking must be false after interrupt")
	}
	if m.usage.compacting {
		t.Fatalf("interrupting running task must reset compacting state")
	}
	if m.pausedCheckpoint != nil {
		t.Fatalf("paused checkpoint must be nil after interrupt: %#v", m.pausedCheckpoint)
	}
	if len(m.entries) == 0 || !strings.Contains(m.entries[len(m.entries)-1].Text, "Task interrupted") {
		t.Fatalf("expected task interrupted notice, got: %#v", m.entries)
	}
	if cmd != nil {
		t.Fatalf("expected nil cmd from interrupt, got %v", cmd)
	}
}

func TestInterruptDuringCompactingRunningTaskWithEsc(t *testing.T) {
	m := newTUIModel(nil, nil, "session-interrupt")
	m.run.processing = true
	m.run.runningExecution = "exec-test-2"
	m.run.thinking = true
	m.usage.compacting = true
	m.usage.compactionStartedAt = time.Now()

	mod, cmd := m.handleKeyPress(tea.KeyPressMsg{Code: tea.KeyEsc})
	m = mod.(*tuiModel)

	if m.run.processing {
		t.Fatalf("Esc must interrupt running task even when compacting was true")
	}
	if m.usage.compacting {
		t.Fatalf("interrupting running task with Esc must reset compacting state")
	}
	if m.pausedCheckpoint != nil {
		t.Fatalf("paused checkpoint must be nil after interrupt: %#v", m.pausedCheckpoint)
	}
	if len(m.entries) == 0 || !strings.Contains(m.entries[len(m.entries)-1].Text, "Task interrupted") {
		t.Fatalf("expected task interrupted notice, got: %#v", m.entries)
	}
	if cmd != nil {
		t.Fatalf("expected nil cmd from interrupt, got %v", cmd)
	}
}

func TestDiscardResetsCompactingState(t *testing.T) {
	m := newTUIModel(nil, nil, "session-discard")
	m.usage.compacting = true
	m.usage.compactionStartedAt = time.Now()
	m.run.compactInFlight = true
	m.pausedCheckpoint = &PausedCheckpoint{ExecutionID: "exec-test-3"}

	mod, _ := m.Update(taskDiscardedMsg{source: discardSourcePausedTask, discarded: true})
	m = mod.(*tuiModel)

	if m.usage.compacting {
		t.Fatalf("discarding task must reset compacting")
	}
	if m.run.compactInFlight {
		t.Fatalf("discarding task must clear compactInFlight")
	}
	if m.pausedCheckpoint != nil {
		t.Fatalf("paused checkpoint must be cleared")
	}
}

func TestCompactingQuitKeyDoubleCtrlC(t *testing.T) {
	m := newTUIModel(nil, nil, "session-quit")
	m.usage.compacting = true
	m.run.compactInFlight = true

	// First Ctrl+C: warns and requests confirmation
	mod, cmd := m.handleKeyPress(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	m = mod.(*tuiModel)
	if cmd != nil {
		t.Fatalf("first Ctrl+C should not quit immediately, got cmd: %v", cmd)
	}
	if !m.run.compactionQuitRequested {
		t.Fatalf("compactionQuitRequested should be set after first Ctrl+C")
	}
	if got := lastEntryText(m); !strings.Contains(got, "Compacting · Ctrl+C again to quit") {
		t.Fatalf("expected double Ctrl+C notice, got: %q", got)
	}

	// Second Ctrl+C: quits cleanly
	mod, cmd = m.handleKeyPress(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	m = mod.(*tuiModel)
	if cmd == nil {
		t.Fatalf("second Ctrl+C must quit application")
	}
	if m.usage.compacting {
		t.Fatalf("quit must reset compacting")
	}
	if m.run.compactInFlight {
		t.Fatalf("quit must reset compactInFlight")
	}
}

func TestCompactionFailureIsOneTaskNotice(t *testing.T) {
	m := newTUIModel(nil, nil, "compact-error")
	m.run.processing = true
	m.run.runningExecution = "exec"
	m.handleRuntimeEvent(core.Event{Kind: core.EventContextCompaction, ExecutionID: "exec", Model: "planning-model", Compaction: &core.ContextCompactionDetails{Stage: "failed", Reason: "threshold", BeforeTokens: 294143, FailureReason: "provider rejected input (validation_error, field input)"}})
	m.recordTaskFailure("exec", "unknown")
	if len(m.entries) != 1 || !strings.Contains(lastEntryText(m), "planning-model") || !strings.Contains(lastEntryText(m), "validation_error") {
		t.Fatalf("failure entries: %#v", m.entries)
	}
}

func TestPendingCommandUpdatesOnlyItsOwnLine(t *testing.T) {
	m := newTUIModel(nil, nil, "session")
	m.width, m.height = 100, 28
	m.updateLayout()
	_, cmd := m.handleSlashCommand("/compact")
	if cmd == nil || len(m.entries) != 1 {
		t.Fatal("missing progress line")
	}
	progress := m.entries[0]
	cancelID := m.addSystemEntry("Cancelling queued task")
	discardID := m.addSystemEntry("Discarding paused task")
	m.addSystemEntry("Unrelated event")
	m.Update(taskDiscardedMsg{entryID: discardID, err: errString("database locked")})
	m.Update(queuedTurnCancelledMsg{entryID: cancelID, executionID: "queued"})
	m.Update(compactDoneMsg{entryID: progress.ID, sessionID: m.sessionID, result: core.CompactionResult{Compacted: true, Turns: 2, Before: 24000, After: 8000}})
	want := []string{"Context compacted · 0s · 24k → 8k · Local", "Queued task cancelled", "Discard failed: database locked", "Unrelated event"}
	if len(m.entries) != len(want) || m.entries[0].ID != progress.ID {
		t.Fatalf("unexpected entries: %+v", m.entries)
	}
	for i, text := range want {
		if m.entries[i].Text != text {
			t.Errorf("entry %d: %q, want %q", i, m.entries[i].Text, text)
		}
	}
	view := m.View().Content
	if strings.Contains(view, "Compacting") || !strings.Contains(view, "Context compacted") {
		t.Fatal("stale progress in rendered transcript")
	}
	m.Update(compactDoneMsg{entryID: progress.ID, sessionID: m.sessionID, bindingGeneration: m.bindingGeneration + 1})
	if m.entries[0].Text != want[0] || len(m.entries) != len(want) {
		t.Fatal("stale completion changed transcript")
	}
}

func TestManualCompactionSettlesOnce(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{{nil, "Nothing to compact"}, {errString("model returned an empty summary: private text"), "Compact failed: model returned an empty summary."}} {
		m := newTUIModel(nil, nil, "session")
		m.handleSlashCommand("/compact")
		m.Update(compactDoneMsg{entryID: m.entries[0].ID, err: tc.err, sessionID: m.sessionID})
		if len(m.entries) != 1 || m.entries[0].Text != tc.want {
			t.Fatal(m.entries)
		}
	}
}

func TestNativeCompactionStatus(t *testing.T) {
	m := newTUIModel(nil, nil, "compact")
	m.Update(compactDoneMsg{sessionID: "compact", result: core.CompactionResult{Compacted: true, Backend: "server", Strategy: "checkpoint", Before: 12000, After: 320}})
	if got := lastEntryText(m); got != "Context compacted · 12k → ~320 · Server" {
		t.Fatal(got)
	}
	result := core.CompactionResult{Compacted: true, Backend: "local", Strategy: "summary", Fallback: "server_unsupported", FallbackReason: "private"}
	if got := formatManualCompactionResult(result, time.Time{}); got != "Context compacted · Local · Server unavailable" {
		t.Fatal(got)
	}
}

func TestManualCompactionPinnedClock(t *testing.T) {
	m := newTUIModel(nil, nil, "clock")
	m.width, m.height = 92, 24
	m.updateLayout()
	height := m.viewport.Height()
	m.input.composer.SetValue("/compact")
	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil || !m.usage.compacting || m.viewport.Height() != height-2 {
		t.Fatalf("manual clock not started: compacting=%v height=%d", m.usage.compacting, m.viewport.Height())
	}
	start := time.Now().Add(-7 * time.Second)
	m.usage.compactionStartedAt = start
	emitCompaction(m, core.ContextCompactionDetails{Stage: "started", Reason: "manual"})
	if m.usage.compactionStartedAt != start {
		t.Fatal("runtime acknowledgement restarted clock")
	}
	_, tick := m.Update(tickMsg(time.Now()))
	view := ansi.Strip(m.View().Content)
	if tick == nil || strings.Count(view, "Compacting") != 1 || !strings.Contains(view, "Compacting context (7s)") || strings.Contains(view, "interrupt") {
		t.Fatalf("manual progress: %q", view)
	}
	m.usage.compactionStartedAt = time.Now().Add(-65 * time.Second)
	m.Update(tickMsg(time.Now()))
	if got := ansi.Strip(m.View().Content); !strings.Contains(got, "Compacting context (1m 5s)") {
		t.Fatalf("clock not refreshed: %q", got)
	}
	m.Update(compactDoneMsg{entryID: m.entries[0].ID, sessionID: m.sessionID, result: core.CompactionResult{Compacted: true, Backend: "server", Before: 9000, After: 500}})
	if got := lastEntryText(m); got != "Context compacted · 1m 5s · 9k → ~500 · Server" {
		t.Fatal(got)
	}
	if _, tick = m.Update(tickMsg(time.Now())); tick != nil || m.viewport.Height() != height || m.workingStatusRow(88) != -1 || strings.Contains(m.View().Content, "Compacting") {
		t.Fatal("clock survived completion")
	}
}

func TestAutomaticCompactionOwnElapsedTime(t *testing.T) {
	m := newTUIModel(nil, nil, "clock")
	m.width, m.height = 92, 24
	m.run.processing = true
	m.run.runningExecution = "exec"
	started := time.Now().Add(-90 * time.Second)
	m.run.taskStartedAt = started
	m.updateLayout()
	emitCompaction(m, core.ContextCompactionDetails{Stage: "started", Reason: "threshold"})
	m.usage.compactionStartedAt = time.Now().Add(-4 * time.Second)
	m.Update(tickMsg(time.Now()))
	if got := ansi.Strip(m.currentWorkingLine(88)); !strings.Contains(got, "Compacting context (4s • esc to interrupt)") || !strings.HasPrefix(scrollPillText(m), "Compacting 4s") {
		t.Fatalf("unexpected automatic progress %q", got)
	}
	emitCompaction(m, core.ContextCompactionDetails{Stage: "completed", Backend: "server", Reason: "threshold"})
	if got := ansi.Strip(m.currentWorkingLine(88)); m.run.taskStartedAt != started || !strings.Contains(got, "1m 30s") || strings.Contains(got, "Compacting") {
		t.Fatalf("lost task time %q", got)
	}
}

func TestCompactionStatusMatchesLiveTask(t *testing.T) {
	m := newTUIModel(nil, nil, "live")
	m.width, m.height = 40, 20
	m.updateLayout()
	send := func(task, stage string) {
		m.processRuntimeEventNoRefresh(core.Event{Kind: core.EventContextCompaction, TaskID: task, OccurredAt: time.Now().Add(-9 * time.Second), Compaction: &core.ContextCompactionDetails{Stage: stage, Backend: "server"}})
	}
	send("current", "started")
	send("old", "completed")
	if !m.usage.compacting || len(m.entries) != 0 {
		t.Fatal("stale completion changed live status")
	}
	rows := strings.Split(ansi.Strip(m.View().Content), "\n")
	y := m.workingStatusRow(36)
	if y < 0 || y+1 >= len(rows) || !strings.Contains(rows[y], "Compacting context (9s)") || strings.TrimSpace(rows[y+1]) != "" {
		t.Fatalf("misplaced status: %d %q", y, rows)
	}
	send("current", "completed")
	if got := lastEntryText(m); got != "Context compacted · 9s · Server" {
		t.Fatal(got)
	}
	for _, width := range []int{20, 32, 36, 80} {
		line := renderCompactionLine(width, 65*time.Second, true)
		if ansi.StringWidth(line) > width || !strings.Contains(line, "1m 5s") {
			t.Fatalf("width %d: %q", width, line)
		}
	}
}

func TestReopenCompactedContext(t *testing.T) {
	m := newTUIModel(nil, nil, "resume")
	saved := core.Session{ID: "resume", ContextEstimate: 26401, UsageRequests: []core.UsageRecord{
		{AgentID: "lead", Purpose: core.UsagePurposeMain, Usage: core.Usage{InputTokens: 115722}},
		{AgentID: "lead", Purpose: core.UsagePurposeCompaction, Usage: core.Usage{InputTokens: 91796}},
	}}
	m.loadTimeline(saved, nil)
	if m.usage.usedContext() != 26401 || m.ensureAgentMetrics("lead").ContextInputTokens != 26401 {
		t.Fatal("timeline reused the last uncompressed input")
	}
	m.applyUsageSnapshot(saved)
	if m.usage.usedContext() != 26401 || m.usage.lastInputTokens != 0 {
		t.Fatal("refresh lost estimate")
	}
	saved.ContextEstimate = 0
	saved.UsageRequests = append(saved.UsageRequests, core.UsageRecord{AgentID: "lead", Purpose: core.UsagePurposeMain, Usage: core.Usage{InputTokens: 29517}})
	m.applyUsageSnapshot(saved)
	if m.usage.usedContext() != 29517 {
		t.Fatal("new measured usage did not supersede estimate")
	}
}
