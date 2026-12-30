package tui

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/afterlune/lune/app/extensions/mcp"
	"github.com/afterlune/lune/app/extensions/workflow/goals"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/charmbracelet/x/ansi"
)

func keyPress(code rune, text string) tea.KeyPressMsg {
	return tea.KeyPressMsg(tea.Key{Code: code, Text: text})
}

func assertLinesFitWidth(t *testing.T, view string, width int) {
	t.Helper()
	plain := ansi.Strip(view)
	for _, line := range strings.Split(plain, "\n") {
		if w := ansi.StringWidth(line); w > width {
			t.Errorf("rendered line exceeds width %d (%d cols): %q", width, w, line)
		}
	}
}

func TestThemeSliderLivePreviewCancelAndDirectKeys(t *testing.T) {
	prev := CurrentThemeMode()
	t.Cleanup(func() { SetThemeMode(prev) })
	SetThemeMode(ThemeModeAuto)

	m := newTUIModel(nil, nil, "theme-slider")
	m.width, m.height = 80, 24
	m.handleSlashCommand("/theme")
	if m.modals.theme == nil || m.modals.theme.Original != ThemeModeAuto {
		t.Fatalf("expected theme slider with original=auto, got %+v", m.modals.theme)
	}

	view := renderThemePicker(m, 70)
	plain := ansi.Strip(view)
	if !strings.Contains(plain, "●") || !strings.Contains(plain, "○") || !strings.Contains(plain, "auto") {
		t.Fatalf("expected horizontal slider track in theme picker:\n%s", plain)
	}
	assertLinesFitWidth(t, view, 70)
	assertLinesFitWidth(t, renderThemePicker(m, 34), 34)

	// Right arrow previews dark immediately.
	m.Update(keyPress(tea.KeyRight, ""))
	if CurrentThemeMode() != ThemeModeDark {
		t.Fatalf("expected live preview dark, got %q", CurrentThemeMode())
	}

	// Esc restores the original theme without adding a transcript entry.
	m.Update(keyPress(tea.KeyEsc, ""))
	if m.modals.theme != nil || CurrentThemeMode() != ThemeModeAuto {
		t.Fatalf("expected Esc to restore auto theme: modal=%v mode=%q", m.modals.theme, CurrentThemeMode())
	}
	if len(m.entries) != 0 {
		t.Fatalf("cancelling theme preview must not log transcript entries, got %+v", m.entries)
	}

	// Direct key 3 applies light immediately in one keypress.
	m.handleSlashCommand("/theme")
	m.Update(keyPress('3', "3"))
	if m.modals.theme != nil || CurrentThemeMode() != ThemeModeLight {
		t.Fatalf("expected key 3 to apply light immediately: modal=%v mode=%q", m.modals.theme, CurrentThemeMode())
	}
}

func TestPermissionSliderClampsAndSupportsDirectKeys(t *testing.T) {
	client := newLazySessionTestCore(t)
	m := newTUIModel(client, nil, "")
	m.width, m.height = 84, 24
	m.permissionMode = core.PermissionReadOnly
	m.planPermission = core.PermissionReadOnly
	m.handleSlashCommand("/permissions")
	if m.modals.permission == nil {
		t.Fatal("expected permission picker to open")
	}

	// Left at read-only must clamp instead of wrapping to full-access!
	m.Update(keyPress(tea.KeyLeft, ""))
	if got := permissionModes[m.modals.permission.Selected]; got != core.PermissionReadOnly {
		t.Fatalf("left from read-only wrapped to %q", got)
	}

	// Direct key 3 jumps to full-access; right clamps at full-access.
	m.Update(keyPress('3', "3"))
	if got := permissionModes[m.modals.permission.Selected]; got != core.PermissionFullAccess {
		t.Fatalf("expected key 3 -> full-access, got %q", got)
	}
	m.Update(keyPress(tea.KeyRight, ""))
	if got := permissionModes[m.modals.permission.Selected]; got != core.PermissionFullAccess {
		t.Fatalf("right from full-access wrapped to %q", got)
	}

	view := renderPermissionPicker(m, 76)
	plain := ansi.Strip(view)
	if !strings.Contains(plain, "●") || !strings.Contains(plain, "Normal") || !strings.Contains(plain, "Plan") {
		t.Fatalf("expected labeled safety tracks in permission picker:\n%s", plain)
	}
	assertLinesFitWidth(t, view, 76)
	assertLinesFitWidth(t, renderPermissionPicker(m, 34), 34)

	// Tab switches to Plan row and key 2 sets workspace.
	m.Update(keyPress(tea.KeyTab, ""))
	m.Update(keyPress('2', "2"))
	m.Update(keyPress(tea.KeyEnter, ""))
	if m.modals.permission != nil {
		t.Fatal("Enter should close permission picker")
	}
	if m.permissionMode != core.PermissionFullAccess || m.planPermission != core.PermissionWorkspace {
		t.Fatalf("unexpected saved pair: normal=%q plan=%q", m.permissionMode, m.planPermission)
	}
}

type fakeInteractiveMCP struct {
	servers []mcp.ServerStatus
	authed  []string
}

func (f *fakeInteractiveMCP) MCPServers() []mcp.ServerStatus {
	out := make([]mcp.ServerStatus, len(f.servers))
	copy(out, f.servers)
	return out
}
func (f *fakeInteractiveMCP) EnableMCPServer(name string) error {
	for i := range f.servers {
		if f.servers[i].Name == name {
			f.servers[i].Enabled = true
			f.servers[i].Connected = true
		}
	}
	return nil
}
func (f *fakeInteractiveMCP) DisableMCPServer(name string) error {
	for i := range f.servers {
		if f.servers[i].Name == name {
			f.servers[i].Enabled = false
			f.servers[i].Connected = false
		}
	}
	return nil
}
func (f *fakeInteractiveMCP) AuthenticateMCPServer(_ context.Context, name string) error {
	f.authed = append(f.authed, name)
	return nil
}

func TestMCPUnifiedManagerAndMemoryCard(t *testing.T) {
	fake := &fakeInteractiveMCP{servers: []mcp.ServerStatus{
		{Name: "engram", Transport: mcp.TransportStdio, Enabled: false, ToolCount: 0, Command: "engram"},
		{Name: "docs", Transport: mcp.TransportStreamableHTTP, Enabled: true, Connected: true, ToolCount: 4, Endpoint: "https://example.invalid/mcp"},
	}}
	m := newTUIModel(nil, nil, "mcp-ui")
	m.width, m.height = 80, 24
	m.mcp = fake

	// Bare /mcp opens unified manager.
	m.handleSlashCommand("/mcp")
	if m.modals.mcp.picker == nil || m.modals.mcp.picker.Action != "" {
		t.Fatalf("expected unified MCP manager, got %+v", m.modals.mcp.picker)
	}
	assertLinesFitWidth(t, renderMCPServerPicker(m, 72), 72)

	// Enter toggles selected server (engram: off -> on).
	m.Update(keyPress(tea.KeyEnter, ""))
	if !fake.servers[0].Enabled {
		t.Fatal("expected Enter to enable engram in unified MCP manager")
	}

	// Task-busy guard blocks toggling while running.
	m.run.processing = true
	m.Update(keyPress(tea.KeyEnter, ""))
	if !fake.servers[0].Enabled || !strings.Contains(m.modals.mcp.picker.Notice, "while a task is running") {
		t.Fatalf("expected busy guard to block toggle, enabled=%v notice=%q", fake.servers[0].Enabled, m.modals.mcp.picker.Notice)
	}
	m.run.processing = false
	m.Update(keyPress(tea.KeyEsc, ""))

	// Bare /memory opens interactive Engram toggle card when engram is configured.
	m.handleSlashCommand("/memory")
	if m.modals.memory == nil {
		t.Fatal("expected /memory to open interactive Engram card")
	}
	assertLinesFitWidth(t, renderMemoryModal(m, 72), 72)
	m.Update(keyPress(tea.KeyEnter, ""))
	if fake.servers[0].Enabled {
		t.Fatal("expected Enter in /memory card to toggle engram off")
	}
	m.Update(keyPress(tea.KeyEsc, ""))
	if m.modals.memory != nil {
		t.Fatal("Esc should close /memory modal")
	}
}

type fakeInteractiveCommands struct {
	items   []core.CommandInfo
	outputs map[string]string
	stopped []string
}

func (f *fakeInteractiveCommands) CommandEvidence(context.Context, string, string, int) ([]core.CommandOutput, error) {
	return nil, nil
}
func (f *fakeInteractiveCommands) ListCommands(context.Context, string) ([]core.CommandInfo, error) {
	return append([]core.CommandInfo(nil), f.items...), nil
}
func (f *fakeInteractiveCommands) ReadCommand(_ context.Context, _, id string, _ core.CommandReadOptions) (core.CommandOutput, error) {
	return core.CommandOutput{Output: f.outputs[id]}, nil
}
func (f *fakeInteractiveCommands) StopCommand(_ context.Context, _, id string) (core.CommandOutput, error) {
	f.stopped = append(f.stopped, id)
	for i := range f.items {
		if f.items[i].ID == id {
			f.items[i].Status = core.CommandCancelled
		}
	}
	return core.CommandOutput{}, nil
}

func TestProcessManagerInlineLogsAndSingleLogShortcut(t *testing.T) {
	m := newTUIModel(nil, nil, "proc-ui")
	m.width, m.height = 84, 24
	m.runtime = &core.SessionRuntime{}
	fake := &fakeInteractiveCommands{
		items: []core.CommandInfo{
			{ID: "cmd-alpha", Command: "echo hello", Status: core.CommandRunning},
			{ID: "cmd-beta", Command: "ls -la", Status: core.CommandSucceeded},
		},
		outputs: map[string]string{"cmd-alpha": "line1\nline2\n", "cmd-beta": "fileA\n"},
	}
	m.commands = fake

	// /ps opens interactive manager.
	m.handleSlashCommand("/ps")
	if !m.modals.process.open || m.modals.process.viewingLogs {
		t.Fatalf("expected /ps list view, got %+v", m.modals.process)
	}
	assertLinesFitWidth(t, renderProcessPicker(m, 76), 76)

	// Enter opens inline logs right inside the modal.
	m.Update(keyPress(tea.KeyEnter, ""))
	if !m.modals.process.viewingLogs || !strings.Contains(m.modals.process.logRaw, "line1") {
		t.Fatalf("expected inline logs for cmd-alpha, got %+v", m.modals.process)
	}
	assertLinesFitWidth(t, renderProcessPicker(m, 76), 76)

	// Esc goes back to process list.
	m.Update(keyPress(tea.KeyEsc, ""))
	if m.modals.process.viewingLogs || !m.modals.process.open {
		t.Fatal("expected Esc in inline logs to return to list view")
	}

	// x stops selected active command in place.
	m.Update(keyPress('x', "x"))
	if len(fake.stopped) != 1 || fake.stopped[0] != "cmd-alpha" {
		t.Fatalf("expected x to stop cmd-alpha, stopped=%v", fake.stopped)
	}
	m.Update(keyPress(tea.KeyEsc, ""))

	// Single command + /logs jumps directly into inline logs.
	fake.items = fake.items[:1]
	m.handleSlashCommand("/logs")
	if !m.modals.process.open || !m.modals.process.viewingLogs || !m.modals.process.singleEntryLogs {
		t.Fatalf("expected /logs with 1 process to jump straight to inline logs, got %+v", m.modals.process)
	}
	m.Update(keyPress(tea.KeyEsc, ""))
	if m.modals.process.open {
		t.Fatal("expected Esc on single-entry logs to close modal")
	}
}

func TestTitleExportInspectorHelpAndGoalInteractiveModals(t *testing.T) {
	m := newTUIModel(nil, nil, "sess-ui")
	m.width, m.height = 84, 24

	// 1. /title interactive edit, paste, Ctrl+U, save.
	m.handleSlashCommand("/title")
	if m.modals.title == nil {
		t.Fatal("expected /title modal")
	}
	m.Update(tea.PasteMsg{Content: "Draft\nTitle"})
	assertLinesFitWidth(t, renderTitleModal(m, 70), 70)
	m.Update(keyPress(tea.KeyEnter, ""))
	if m.modals.title != nil || m.sessionTitle != "Draft Title" {
		t.Fatalf("expected saved title 'Draft Title', got %q (modal=%v)", m.sessionTitle, m.modals.title)
	}

	// 2. /export format slider + path edit.
	m.handleSlashCommand("/export")
	if m.modals.export == nil || m.modals.export.formatIndex != 0 {
		t.Fatalf("expected /export modal defaulting to markdown, got %+v", m.modals.export)
	}
	m.Update(keyPress('2', "2"))
	if m.modals.export.formatIndex != 1 || !strings.HasSuffix(m.modals.export.previewPath(), ".html") {
		t.Fatalf("expected key 2 to select HTML, got %+v", m.modals.export)
	}
	m.Update(keyPress(tea.KeyTab, ""))
	m.Update(tea.PasteMsg{Content: "out.html"})
	assertLinesFitWidth(t, renderExportModal(m, 70), 70)
	m.Update(keyPress(tea.KeyEsc, ""))
	m.Update(keyPress(tea.KeyEsc, ""))

	// 3. /status & /context tabbed Inspector.
	m.handleSlashCommand("/status")
	if m.modals.inspector == nil || m.modals.inspector.tab != 0 {
		t.Fatalf("expected inspector on Status tab, got %+v", m.modals.inspector)
	}
	assertLinesFitWidth(t, renderInspectorModal(m, 76), 76)
	m.Update(keyPress(tea.KeyTab, ""))
	if m.modals.inspector.tab != 1 {
		t.Fatalf("expected Tab to switch to Context tab, got %d", m.modals.inspector.tab)
	}
	assertLinesFitWidth(t, renderInspectorModal(m, 76), 76)
	m.Update(keyPress(tea.KeyEsc, ""))

	// 4. /help searchable command palette executes selected command on Enter.
	m.handleSlashCommand("/help")
	if m.modals.help == nil {
		t.Fatal("expected /help palette modal")
	}
	m.Update(tea.PasteMsg{Content: "/theme"})
	assertLinesFitWidth(t, renderHelpModal(m, 76), 76)
	m.Update(keyPress(tea.KeyEnter, ""))
	if m.modals.help != nil || m.modals.theme == nil {
		t.Fatalf("expected Enter in /help to execute /theme: help=%v theme=%v", m.modals.help, m.modals.theme)
	}
	m.Update(keyPress(tea.KeyEsc, ""))

	// 5. /goal manage mode renders continuous budget slider and clear confirm cleanly.
	budget := int64(100_000)
	m.run.goal = &goals.Goal{ID: "g1", Status: goals.StatusPaused, Objective: "Ship clean TUI", TokensUsed: 25_000, TokenBudget: &budget}
	m.modals.open()
	m.modals.goal = &goalModalState{objective: m.run.goal.Objective, budgetTokens: budget, focus: -1}
	assertLinesFitWidth(t, renderGoalModal(m, 76), 76)
	m.Update(keyPress('b', "b"))
	if !m.modals.goal.editingBudget {
		t.Fatal("expected 'b' to open goal budget slider")
	}
	m.Update(keyPress(tea.KeyRight, ""))
	if m.modals.goal.budgetTokens <= budget {
		t.Fatalf("expected continuous budget slider to increase above %d, got %d", budget, m.modals.goal.budgetTokens)
	}
	assertLinesFitWidth(t, renderGoalModal(m, 76), 76)
	m.Update(keyPress(tea.KeyEsc, ""))
	m.Update(keyPress(tea.KeyEsc, ""))

	// 6. /cancel-queue opens picker when multiple turns are queued.
	m.run.queuedTurns = []QueuedItem{{ExecutionID: "q1"}, {ExecutionID: "q2"}}
	m.entries = append(m.entries,
		TranscriptEntry{Kind: KindQueued, ToolCallID: "q1", Text: "first queued prompt"},
		TranscriptEntry{Kind: KindQueued, ToolCallID: "q2", Text: "second queued prompt"},
	)
	m.handleSlashCommand("/cancel-queue")
	if m.modals.queue == nil {
		t.Fatal("expected /cancel-queue with >1 items to open queue picker")
	}
	qView := renderQueueModal(m, 72)
	if !strings.Contains(ansi.Strip(qView), "first queued prompt") || !strings.Contains(ansi.Strip(qView), "second queued prompt") {
		t.Fatalf("expected queued prompt labels in picker:\n%s", ansi.Strip(qView))
	}
	assertLinesFitWidth(t, qView, 72)
	m.Update(keyPress(tea.KeyEsc, ""))
}
