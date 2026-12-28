package tui

import (
	"context"
	"encoding/json"
	modeladapters "github.com/afterlune/lune/app/adapters/model"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/charmbracelet/x/ansi"
)

func TestFooterLiveTokenDiagnostics(t *testing.T) {
	m := newTUIModel(nil, nil, "test-sess")
	m.usage.estimatedInputTokens = 12400
	m.usage.contextWindow = 200000
	m.usage.totalInputTokens = 15000
	m.usage.cacheInput = m.usage.totalInputTokens
	m.usage.cachedTokens = 12750 // 85% cache
	m.usage.totalOutputTokens = 9500
	m.usage.totalTokens = 24500
	m.ensureAgentMetrics("lead").Speed.GenerationTPS = 48.5

	summary := formatContextAndTokenSummary(m, 120)
	if !strings.Contains(summary, "Context: 12.4k/200k (6.2%)") {
		t.Fatalf("expected used/total ctx in summary, got: %q", summary)
	}
	if !strings.Contains(summary, "Cache: 85%") {
		t.Fatalf("expected cache 85%% in summary, got: %q", summary)
	}
	if !strings.Contains(summary, "48.5 tok/s") {
		t.Fatalf("expected 48.5 tok/s in summary, got: %q", summary)
	}
	if !strings.Contains(summary, "Total: 24.5k tok") {
		t.Fatalf("expected Total: 24.5k tok in summary, got: %q", summary)
	}

	for _, width := range []int{60, 80, 90} {
		footer := ansi.Strip(renderFooter(m, width))
		if !strings.Contains(footer, "48.5 tok/s") {
			t.Fatalf("missing speed at %d columns: %s", width, footer)
		}
	}
	footer := ansi.Strip(renderFooter(m, 120))
	if !strings.Contains(footer, "Context: 12.4k/200k (6.2%)") {
		t.Fatalf("expected footer line 2 to show context metrics, got:\n%s", footer)
	}
	if !strings.Contains(footer, "48.5 tok/s") || !strings.Contains(footer, "Total: 24.5k tok") {
		t.Fatalf("expected footer line 2 to show speed and total, got:\n%s", footer)
	}
}

func TestModelDisplayName(t *testing.T) {
	m := newTUIModel(nil, nil, "sess-1")
	m.currentModel = "claude-3-7-sonnet"

	// When no client or profiles loaded, fallback to currentModel
	if got := m.currentModelDisplayName(); got != "claude-3-7-sonnet" {
		t.Fatalf("expected fallback model name, got: %q", got)
	}
}

func TestContextMetricsUseLatestPromptNotCumulative(t *testing.T) {
	m := newTUIModel(nil, nil, "test-sess")
	m.usage.contextWindow = 1000000
	m.usage.lastInputTokens = 42000
	m.usage.totalInputTokens = 794000
	m.usage.totalOutputTokens = 12000
	m.usage.totalTokens = 806000
	m.usage.cacheInput = m.usage.totalInputTokens
	m.usage.cachedTokens = 754300 // ~95%
	m.ensureAgentMetrics("lead").Speed.GenerationTPS = 20.4

	summary := formatContextAndTokenSummary(m, 120)
	if !strings.Contains(summary, "Context: 42k/1M (4.2%)") {
		t.Fatalf("expected Context to use lastInputTokens (42k/1M (4.2%%)), got: %q", summary)
	}
	if !strings.Contains(summary, "Total: 806k tok") {
		t.Fatalf("expected Total to show cumulative sum (806k tok), got: %q", summary)
	}
	if !strings.Contains(summary, "Cache: 95%") {
		t.Fatalf("expected Cache: 95%%, got: %q", summary)
	}
}

func TestEffortPickerPersistsWithoutSwitchingModelProfile(t *testing.T) {
	tmpDir := t.TempDir()
	projectConfig := `{"models":{"providers":{"host":{"protocol":"responses","baseURL":"https://example.invalid","apiKey":"test-key"}},"profiles":{"alpha":{"provider":"host","model":"shared-model","displayName":"Alpha"},"beta":{"provider":"host","model":"shared-model","displayName":"Beta"}},"defaultProfile":"alpha"},"runtime":{"maxParallelAgents":8}}`
	if err := os.WriteFile(filepath.Join(tmpDir, "config.json"), []byte(projectConfig), 0600); err != nil {
		t.Fatal(err)
	}
	client, err := core.New(core.Config{Workspace: tmpDir, ProjectConfig: loadTUITestProject(t, tmpDir), ProtocolAdapters: modeladapters.Adapters()})
	if err != nil {
		t.Fatalf("failed to create core: %v", err)
	}
	defer client.Close(context.Background())

	ctx := context.Background()
	sess, err := client.CreateSessionWithSettings(ctx, json.RawMessage("null"), core.SessionSettings{ReasoningEffort: "max"})
	if err != nil {
		t.Fatal(err)
	}
	m := newTUIModel(client, nil, sess.ID)

	// Both profiles run the same model ID; the footer must still identify the
	// active profile, not whichever profile happens to sort first.
	m.handleSlashCommand("/model beta")
	if m.currentModelProfile != "beta" {
		t.Fatalf("expected active profile beta, got %q", m.currentModelProfile)
	}
	if got := m.currentModelDisplayName(); got != "Beta" {
		t.Fatalf("expected display name Beta, got %q", got)
	}

	m.handleSlashCommand("/effort")
	for i := 0; i < 2; i++ {
		m.handleKeyPress(tea.KeyPressMsg{Code: tea.KeyLeft})
	}
	m.handleKeyPress(tea.KeyPressMsg{Code: tea.KeyEnter})

	saved, err := client.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Settings.ModelProfile != "beta" {
		t.Fatalf("effort change must not switch model profile, got %q", saved.Settings.ModelProfile)
	}
	if saved.Settings.ReasoningEffort != "high" {
		t.Fatalf("expected persisted effort high, got %q", saved.Settings.ReasoningEffort)
	}
	footer := ansi.Strip(renderFooter(m, 300))
	if !strings.Contains(footer, "Beta . high") {
		t.Fatalf("expected footer to show model and effort, got:\n%s", footer)
	}
	if !strings.Contains(footer, "agents 0 active · disabled") {
		t.Fatalf("expected footer to show delegation disabled despite scheduler concurrency, got:\n%s", footer)
	}
}

func TestEffortPickerRendering(t *testing.T) {
	m := newTUIModel(nil, nil, "test-sess")
	m.reasoningEffort = "high"
	m.effortPicker = &ActiveEffortPicker{Selected: 4}
	rendered := ansi.Strip(renderEffortPicker(m, 80))
	for _, want := range []string{"Reasoning effort", "●", "high · current", "←→ adjust", "Enter apply"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("expected effort picker to contain %q, got:\n%s", want, rendered)
		}
	}
	if strings.Contains(rendered, "5. high") {
		t.Fatalf("effort options are still rendered vertically:\n%s", rendered)
	}
	theme := activeTheme()
	if got := effortPickerTrackColor(4, 7, theme); got != theme.AccentBlue {
		t.Fatalf("regular effort color = %q, want %q", got, theme.AccentBlue)
	}
	if got := effortPickerTrackColor(6, 7, theme); got != theme.WarningAmber {
		t.Fatalf("max effort color = %q, want %q", got, theme.WarningAmber)
	}
}

func TestFooterShowsReasoningEffortBesideModel(t *testing.T) {
	m := newTUIModel(nil, nil, "test-sess")
	m.currentModel = "deepseek-flash"
	m.currentModelProfile = "deepseek-flash"
	m.reasoningEffort = "high"
	m.width = 140
	footer := ansi.Strip(renderFooter(m, 140))
	if !strings.Contains(footer, "deepseek-flash . high") {
		t.Fatalf("expected reasoning effort beside the model name, got:\n%s", footer)
	}

	m.reasoningEffort = ""
	footer = ansi.Strip(renderFooter(m, 140))
	if !strings.Contains(footer, "deepseek-flash . Auto") {
		t.Fatalf("expected Auto effort label, got:\n%s", footer)
	}
}

func TestEffortCommandOpensInteractivePicker(t *testing.T) {
	m := newTUIModel(nil, nil, "test-sess")

	// 1. Initial effort is max.
	if got := m.currentReasoningEffort(); got != "max" {
		t.Fatalf("expected max effort initially, got: %q", got)
	}

	// 2. /effort without arguments opens the interactive picker instead of printing usage.
	m.handleSlashCommand("/effort")
	if m.effortPicker == nil {
		t.Fatalf("expected /effort to open the interactive effort picker")
	}
	if m.effortPicker.Selected != 6 {
		t.Fatalf("expected picker to start at current level (max), got %d", m.effortPicker.Selected)
	}
	if len(m.entries) != 0 {
		t.Fatalf("expected no system entry when opening the picker, got: %+v", m.entries)
	}

	// 3. Move left from max to "high" (index 4) and apply with Enter.
	for i := 0; i < 2; i++ {
		m.handleKeyPress(tea.KeyPressMsg{Code: tea.KeyLeft})
	}
	if m.effortPicker == nil || m.effortPicker.Selected != 4 {
		t.Fatalf("expected picker selection at high, got %+v", m.effortPicker)
	}
	m.handleKeyPress(tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.effortPicker != nil {
		t.Fatalf("expected picker to close after applying")
	}
	if m.reasoningEffort != "high" {
		t.Fatalf("expected reasoningEffort 'high', got: %q", m.reasoningEffort)
	}
	last := m.entries[len(m.entries)-1]
	if !strings.Contains(last.Text, "Effort · `high`") {
		t.Fatalf("expected set confirmation, got: %q", last.Text)
	}

	// 4. Reopening the picker selects the active level.
	m.handleSlashCommand("/effort")
	if m.effortPicker == nil || m.effortPicker.Selected != 4 {
		t.Fatalf("expected picker to remember active level high, got %+v", m.effortPicker)
	}
	m.handleKeyPress(tea.KeyPressMsg{Code: tea.KeyEsc})
	if m.effortPicker != nil {
		t.Fatalf("expected Esc to close the picker")
	}

	// 5. "default" is no longer an available reasoning effort.
	m.handleSlashCommand("/effort default")
	if m.reasoningEffort != "high" {
		t.Fatalf("invalid effort changed the current value: %q", m.reasoningEffort)
	}
	last = m.entries[len(m.entries)-1]
	if !strings.Contains(last.Text, "Invalid reasoning effort `default`") {
		t.Fatalf("expected default effort to be rejected, got: %q", last.Text)
	}

	// 6. Invalid effort level
	m.handleSlashCommand("/effort super-turbo")
	last = m.entries[len(m.entries)-1]
	if !strings.Contains(last.Text, "Invalid reasoning effort `super-turbo`") {
		t.Fatalf("expected invalid effort error, got: %q", last.Text)
	}
}

func TestEffortPickerHorizontalKeysClampAtEnds(t *testing.T) {
	m := newTUIModel(nil, nil, "test-sess")
	m.effortPicker = &ActiveEffortPicker{Selected: 0}
	m.handleKeyPress(tea.KeyPressMsg{Code: tea.KeyLeft})
	m.handleKeyPress(tea.KeyPressMsg{Code: tea.KeyLeft})
	if m.effortPicker.Selected != -1 {
		t.Fatalf("left did not stop at Auto: %d", m.effortPicker.Selected)
	}
	m.effortPicker.Selected = len(reasoningEffortOptions()) - 1
	m.handleKeyPress(tea.KeyPressMsg{Code: tea.KeyRight})
	if m.effortPicker.Selected != len(reasoningEffortOptions())-1 {
		t.Fatalf("right at max moved to %d", m.effortPicker.Selected)
	}
}

func TestStreamingGenerationSpeedCalculation(t *testing.T) {
	m := newTUIModel(nil, nil, "session")
	m.run.processing = true
	m.run.runningExecution = "task"
	lead := m.ensureAgentMetrics("lead")
	stream := core.Event{Kind: core.EventModelStream, ExecutionID: "task", AgentID: "lead", Stream: &core.ModelStreamEvent{Type: "text_delta", Delta: "out", LiveTokensPerSecond: 50}}
	m.processRuntimeEventNoRefresh(stream)
	if agentSpeedLabel(lead) != "— tok/s" {
		t.Fatal("stale sample")
	}
	summary := core.GenerationMetrics{Version: 3, ExecutionID: "task", Requests: 2, GenerationTPS: 240, ThroughputTPS: 120, AverageTTFTMs: 250, TTFTSamples: 2}
	usage := usageFixture(core.UsageTotals{Requests: 1, Input: 0, Output: 120, Cached: 0}, core.Event{Kind: core.EventUsage, ExecutionID: "task", RequestID: "q", AgentID: "lead", RequestDurationMs: 1000, Speed: summary, Usage: core.Usage{OutputTokens: 120}})
	m.processRuntimeEventNoRefresh(usage)
	m.processRuntimeEventNoRefresh(usage)
	if lead.Speed != summary || lead.OutputTokens != 120 || agentSpeedLabel(lead) != "240.0 tok/s" {
		t.Fatalf("usage: %+v", lead)
	}
	for _, part := range []string{"240.0 tok/s", "120.0 tok/s", "0.25s"} {
		if !strings.Contains(m.renderStatusTable(), part) {
			t.Fatal(part)
		}
	}
	stream.Stream.LiveTokensPerSecond = 600
	m.processRuntimeEventNoRefresh(stream)
	if lead.Speed != summary || agentSpeedLabel(lead) != "240.0 tok/s" {
		t.Fatal("stream overrode settled speed")
	}
}

func TestCacheCoverageDistinguishesUnknownFromZero(t *testing.T) {
	m := newTUIModel(nil, nil, "scope")
	zero := core.Usage{InputTokens: 100, InputTokensDetails: core.TokenInputDetails{CacheReported: true}}
	m.usage.applyTotals(core.UsageTotals{Input: 100, CacheInput: 100})
	m.usage.applyLeadRequest(zero, 0, 10000, "one", 1, nil)
	if !strings.Contains(formatContextAndTokenSummary(m, 200), "Cache: 0% session") || !strings.Contains(m.usage.lastCacheLabel(), "100 uncached") {
		t.Fatal("reported zero is a cache miss")
	}
	unknown := core.Usage{InputTokens: 400}
	m.usage.applyTotals(core.UsageTotals{Input: 500, CacheInput: 100})
	m.usage.applyLeadRequest(unknown, 0, 10000, "two", 1, nil)
	if !strings.Contains(formatContextAndTokenSummary(m, 200), "Cache: — session") || m.usage.lastCacheLabel() != "unavailable" {
		t.Fatal("absent counter became a measured miss")
	}
	m.usage.applyTotals(core.UsageTotals{Input: 500, CacheInput: 100})
	if !strings.Contains(formatContextAndTokenSummary(m, 200), "Cache: — session") {
		t.Fatal("restored mixed coverage")
	}
}

func TestEffortPickerAuto(t *testing.T) {
	m := newTUIModel(nil, nil, "")
	m.handleSlashCommand("/effort auto")
	if m.currentReasoningEffort() != "" || m.currentReasoningEffortLabel() != "Auto" {
		t.Fatal("Auto was not selected")
	}
	m.handleSlashCommand("/effort")
	if m.effortPicker == nil || m.effortPicker.Selected != -1 {
		t.Fatal("Auto was not restored")
	}
}
func TestFooterUsesAuthoritativeTotal(t *testing.T) {
	for _, totals := range []core.UsageTotals{{Input: 100, Output: 20, Total: 140}, {Total: 60}} {
		var u sessionUsage
		u.applyTotals(totals)
		if u.totalTokens != totals.Total {
			t.Errorf("footer total=%d want %d", u.totalTokens, totals.Total)
		}
	}
}

func TestUsageAcrossAgentAndExport(t *testing.T) {
	m := newTUIModel(nil, nil, "s")
	totals := core.UsageTotals{Requests: 1, Measured: 1, Input: 100, Output: 20, Total: 140}
	m.applyUsageSnapshot(core.Session{SessionUsage: totals, AgentUsage: map[string]core.UsageTotals{"lead": totals}})
	if m.agentMetric("lead").TotalTokens != 140 || !strings.Contains(formatContextAndTokenSummary(m, 0), "Total: 140 tok") {
		t.Fatal("agent or footer recalculated total")
	}
	snap := m.snapshotForExport()
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	if _, err := snap.exportJSONL(path, "title", "model", 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var meta struct {
		Usage map[string]int64 `json:"token_usage"`
	}
	if json.NewDecoder(strings.NewReader(string(data))).Decode(&meta) != nil || meta.Usage["total_tokens"] != 140 {
		t.Fatal("missing submitted total")
	}
}
