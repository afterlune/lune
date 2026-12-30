package tui

import (
	"context"
	"fmt"
	"time"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/terminaltext"
)

// handleCompactionEvent keeps the footer honest while Core compacts the context:
// the session totals never change, the context budget switches to the compacted
// estimate as soon as Core reports it, and manual compaction markers survive until
// the next authoritative usage report.
func (m *tuiModel) handleCompactionEvent(event core.Event) {
	details := event.Compaction
	mode := details.Backend
	if mode == "" {
		mode = "local"
	}
	manual := details.Reason == "manual"
	m.view.invalidateLive()
	switch details.Stage {
	case "started":
		m.usage.beginCompaction(event.TaskID, event.OccurredAt)
		main := m.ensureAgentMetrics("lead")
		main.Activity = "Compacting"
	case "completed":
		started := m.usage.compactionStartedAt
		if !m.usage.compacting {
			started = time.Time{}
		}
		m.usage.finishCompaction(details.AfterTokens)
		if details.AfterTokens > 0 {
			m.restoreCompactedMetrics(details.AfterTokens)
		}
		if !manual {
			m.addSystemEntry(compactionNotice(started, mode == "server", details.BeforeTokens, details.AfterTokens))
		}
	case "fallback":
		m.usage.finishCompaction(0)
		if !manual && mode == "server" {
			m.addSystemEntry("Provider compaction unavailable · Using local summary")
		}
	case "skipped":
		m.usage.finishCompaction(0)
	case "failed":
		m.usage.finishCompaction(0)
		if !manual {
			reason := details.FailureReason
			if reason == "" {
				reason = "could not compact this session"
			}
			m.addSystemEntry("Compact failed: " + reason + ".")
		}
	default:
		return
	}
	if details.Stage != "started" && m.run.processing {
		m.ensureAgentMetrics("lead").Activity = "Thinking"
	}
	m.updateLayout()
}

func compactionNotice(started time.Time, server bool, before, after int64) string {
	message := "Context compacted"
	if !started.IsZero() {
		message += " · " + formatDuration(time.Since(started).Truncate(time.Second))
	}
	return message + " · " + terminaltext.CompactionStats(server, before, after)
}

func formatManualCompactionResult(result core.CompactionResult, started time.Time) string {
	message := compactionNotice(started, result.Backend == "server", result.Before, result.After)
	if result.FallbackBackend() == "server" {
		return message + " · Server unavailable"
	}
	if result.Fallback != "" {
		// One marker only; the reason belongs in the log, not the transcript.
		message += " !"
	}
	return message
}

// compactionSettingsLabel describes the project's auto-compaction policy in the
// diagnostics panels; it is display-only and never writes configuration.
func (m *tuiModel) compactionSettingsLabel() string {
	if m.client == nil {
		return ""
	}
	var settings core.SessionSettings
	if m.sessionID != "" {
		saved, _ := m.client.GetSession(context.Background(), m.sessionID)
		settings = saved.Settings
	}
	defaults := m.compactionDefaults(settings)
	if !defaults.AutoCompact {
		return "off"
	}
	ratio := defaults.AutoCompactThreshold
	window := m.usage.contextWindow
	if window <= 0 {
		window = defaults.ContextWindow
	}
	threshold := compactionThresholdTokens(window, defaults.ReserveOutputTokens, ratio)
	return fmt.Sprintf("on at %.0f%% (%s tokens)", ratio*100, formatTokens(threshold))
}

// compactionThresholdTokens mirrors Core's auto-compaction threshold so the
// diagnostics panels can show when the next automatic pass will start.
func compactionThresholdTokens(window, reserve int64, ratio float64) int64 {
	usable := window - reserve
	if usable <= 0 || ratio <= 0 {
		return 0
	}
	threshold := int64(float64(usable) * ratio)
	if threshold < 1 {
		return 1
	}
	return threshold
}

func (m *tuiModel) compactionDefaults(settings core.SessionSettings) core.ContextDefaults {
	d := m.client.ProjectContextDefaults()
	if settings.ReserveOutputTokens != nil {
		d.ReserveOutputTokens = *settings.ReserveOutputTokens
	}
	if settings.AutoCompact != nil {
		d.AutoCompact = *settings.AutoCompact
	}
	if settings.AutoCompactThreshold != nil {
		d.AutoCompactThreshold = *settings.AutoCompactThreshold
	}
	if m.orchestrator.Enabled {
		role := m.orchestrator.Lead(m.planMode)
		if role.AutoCompact != nil {
			d.AutoCompact = *role.AutoCompact
		}
		if role.AutoCompactThreshold != nil {
			d.AutoCompactThreshold = *role.AutoCompactThreshold
		}
	}
	if d.AutoCompactThreshold <= 0 {
		d.AutoCompactThreshold = core.DefaultAutoCompactThreshold
	}
	return d
}
