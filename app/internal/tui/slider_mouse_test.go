package tui

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	modeladapters "github.com/afterlune/lune/app/adapters/model"
	"github.com/afterlune/lune/app/extensions/workflow/goals"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/settings"
	"github.com/charmbracelet/x/ansi"
)

func TestContinuousSliderMappingAndStepping(t *testing.T) {
	ctxSpec := contextWindowSliderSpec(272_000, 0)
	if ctxSpec.Max != 4_000_000 {
		t.Fatalf("default context slider max = %d, want 4000000 (4M)", ctxSpec.Max)
	}
	if got := sliderValueFromPos(ctxSpec, 1.0); got != 4_000_000 {
		t.Fatalf("pos 1.0 should map to 4M, got %d", got)
	}
	if got := sliderValueFromPos(ctxSpec, 0); got != 0 {
		t.Fatalf("pos 0 should map to Auto (0), got %d", got)
	}
	mid := sliderValueFromPos(ctxSpec, 0.5)
	if mid <= ctxSpec.Min || mid >= ctxSpec.Max {
		t.Fatalf("mid value out of range: %d (min=%d max=%d)", mid, ctxSpec.Min, ctxSpec.Max)
	}
	// Round-trip stability
	pos := sliderPosFromValue(ctxSpec, 512_000)
	back := sliderValueFromPos(ctxSpec, pos)
	if back < 496_000 || back > 528_000 {
		t.Fatalf("512K round-trip drifted too far: %d", back)
	}
	// Stepping beyond provider default is allowed (upward override).
	next := sliderStepValue(ctxSpec, 272_000, 1, false)
	if next <= 272_000 {
		t.Fatalf("expected upward override past 272K, got %d", next)
	}
	// Percent slider spans 1..100 linearly with 0=Off.
	pctSpec := compactThresholdSliderSpec()
	if got := sliderValueFromPos(pctSpec, 0); got != 0 {
		t.Fatalf("pct 0 should be Off, got %d", got)
	}
	if got := sliderStepValue(pctSpec, 80, 1, false); got != 81 {
		t.Fatalf("pct fine step from 80 = %d, want 81", got)
	}
	// Track rendering uses a single consistent dash glyph and fixed width across values & focus states.
	const trackWidth = 24
	for _, focused := range []bool{false, true} {
		for _, val := range []int64{0, 16_000, 512_000, 4_000_000} {
			track, _ := renderContinuousSlider(ctxSpec, val, focused, false, "", "#58A6FF", trackWidth)
			plain := ansi.Strip(track)
			if strings.ContainsRune(plain, '━') {
				t.Fatalf("track must not mix heavy dash ━: %q", plain)
			}
			if w := ansi.StringWidth(plain); w != trackWidth {
				t.Fatalf("track width changed for focused=%v val=%d: got %d, want %d (%q)", focused, val, w, trackWidth, plain)
			}
		}
	}
}

func TestModelPickerInlineSlidersAllowUpwardOverride(t *testing.T) {
	project := core.DefaultProjectConfig()
	project.Models = model.Config{
		Providers: map[string]model.ProviderConfig{
			"gpt": {Protocol: "responses", BaseURL: "https://example.invalid"},
		},
		Profiles: map[string]model.ModelProfile{
			"sol": {Provider: "gpt", Model: "gpt-6.2-sol", ContextWindow: 272_000, MaxOutputTokens: 16_000},
		},
		DefaultProfile: "sol",
	}
	client, err := core.New(core.Config{Workspace: t.TempDir(), ProjectConfig: &project, ProtocolAdapters: modeladapters.Adapters()})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close(context.Background())

	m := newTUIModel(client, nil, "")
	m.width, m.height = 96, 30
	m.handleSlashCommand("/model")
	if m.modals.model == nil || !m.modals.model.withBudget || !m.modals.model.inModels {
		t.Fatalf("expected /model picker with budget sliders, got %+v", m.modals.model)
	}

	view := renderModelPicker(m, 80)
	if !strings.Contains(view, "Context") || !strings.Contains(view, "Output") || !strings.Contains(view, "Compact") {
		t.Fatalf("expected Context/Output/Compact sliders in /model picker:\n%s", view)
	}
	assertLinesFitWidth(t, view, 80)

	// Tab to Context, enter custom 512K (above provider default 272K), commit custom, Enter applies.
	m.Update(keyPress(tea.KeyTab, ""))
	if m.modals.model.focus != 1 {
		t.Fatalf("expected focus on Context slider (1), got %d", m.modals.model.focus)
	}
	for _, ch := range "512K" {
		m.Update(keyPress(ch, string(ch)))
	}
	m.Update(keyPress(tea.KeyEnter, "")) // commit custom input
	if m.modals.model.contextWindow == nil || *m.modals.model.contextWindow != 512_000 {
		t.Fatalf("expected custom context 512K, got %v", m.modals.model.contextWindow)
	}
	// Tab to Output, set 32K (above provider default 16K).
	m.Update(keyPress(tea.KeyTab, ""))
	for _, ch := range "32K" {
		m.Update(keyPress(ch, string(ch)))
	}
	m.Update(keyPress(tea.KeyEnter, ""))
	// Tab to Compact, set 70%.
	m.Update(keyPress(tea.KeyTab, ""))
	for _, ch := range "70%" {
		m.Update(keyPress(ch, string(ch)))
	}
	m.Update(keyPress(tea.KeyEnter, ""))
	// Enter applies model + all 3 settings.
	m.Update(keyPress(tea.KeyEnter, ""))
	if m.modals.model != nil {
		t.Fatal("expected /model picker to close after apply")
	}
	if m.sessionContextWindow == nil || *m.sessionContextWindow != 512_000 {
		t.Fatalf("session context = %v, want 512000", m.sessionContextWindow)
	}
	if m.sessionMaxOutputTokens == nil || *m.sessionMaxOutputTokens != 32_000 {
		t.Fatalf("session max output = %v, want 32000", m.sessionMaxOutputTokens)
	}
	if m.sessionAutoCompactThreshold == nil || *m.sessionAutoCompactThreshold != 0.70 {
		t.Fatalf("session compact threshold = %v, want 0.70", m.sessionAutoCompactThreshold)
	}
	if m.usage.contextWindow != 512_000 {
		t.Fatalf("usage contextWindow = %d, want 512000 (upward override)", m.usage.contextWindow)
	}
}

func TestMouseDragSlidersAndClickAutocomplete(t *testing.T) {
	prevTheme := CurrentThemeMode()
	t.Cleanup(func() { SetThemeMode(prevTheme) })
	SetThemeMode(ThemeModeAuto)

	m := newTUIModel(nil, nil, "mouse-ui")
	m.width, m.height = 96, 30
	m.updateLayout()

	// 1. /theme slider: mouse click on right end previews light, drag left previews auto.
	m.handleSlashCommand("/theme")
	lines, startY, _ := m.overlayGeometry()
	themeRow := -1
	var drag *sliderDragState
	for i, line := range lines {
		if d := m.sliderRegionOnRow(line); d != nil {
			themeRow = startY + i
			drag = d
			break
		}
	}
	if themeRow < 0 || drag == nil {
		t.Fatalf("could not locate theme slider hit region in:\n%s", strings.Join(lines, "\n"))
	}
	m.Update(tea.MouseClickMsg{Button: tea.MouseLeft, X: drag.colEnd - 1, Y: themeRow})
	if CurrentThemeMode() != ThemeModeLight {
		t.Fatalf("click at right edge of theme slider got %q, want light", CurrentThemeMode())
	}
	m.Update(tea.MouseMotionMsg{X: drag.colStart, Y: themeRow})
	if CurrentThemeMode() != ThemeModeAuto {
		t.Fatalf("drag to left edge of theme slider got %q, want auto", CurrentThemeMode())
	}
	m.Update(tea.MouseReleaseMsg{Button: tea.MouseLeft, X: drag.colStart, Y: themeRow})
	if m.input.draggingSlider != nil {
		t.Fatal("mouse release should clear draggingSlider")
	}
	m.Update(keyPress(tea.KeyEsc, ""))

	// 2. /effort slider: mouse click + drag + wheel.
	m.handleSlashCommand("/effort")
	lines, startY, _ = m.overlayGeometry()
	effortRow := -1
	drag = nil
	for i, line := range lines {
		if d := m.sliderRegionOnRow(line); d != nil {
			effortRow = startY + i
			drag = d
			break
		}
	}
	if effortRow < 0 || drag == nil {
		t.Fatal("could not locate effort slider hit region")
	}
	m.Update(tea.MouseClickMsg{Button: tea.MouseLeft, X: drag.colEnd - 1, Y: effortRow})
	if m.effortPicker.Selected != len(reasoningEffortOptions())-1 {
		t.Fatalf("click right edge of effort slider selected %d, want max", m.effortPicker.Selected)
	}
	m.Update(tea.MouseWheelMsg{Button: tea.MouseWheelDown, X: drag.colStart + 2, Y: effortRow})
	if m.effortPicker.Selected != len(reasoningEffortOptions())-2 {
		t.Fatalf("wheel down should decrement effort, got %d", m.effortPicker.Selected)
	}
	m.Update(keyPress(tea.KeyEsc, ""))

	// 3. Click on / autocomplete row executes command in 1 click!
	m.input.autocompleteOpen = true
	m.input.autocompleteMode = AutocompleteModeCommand
	m.input.autocompleteItems = []AutocompleteItem{{Command: "/theme", Description: "theme"}}
	m.input.autocompleteIndex = 0
	_, acStartY, _ := m.overlayGeometry()
	m.Update(tea.MouseClickMsg{Button: tea.MouseLeft, X: 4, Y: acStartY})
	if m.modals.theme == nil {
		t.Fatal("clicking /theme in autocomplete should open theme slider immediately")
	}
	m.Update(keyPress(tea.KeyEsc, ""))
}

func TestPerSessionPreferencesAndLastOpenedInheritance(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	project := core.DefaultProjectConfig()
	project.Models = model.Config{
		Providers: map[string]model.ProviderConfig{
			"host": {Protocol: "responses", BaseURL: "https://example.invalid"},
		},
		Profiles: map[string]model.ModelProfile{
			"m1": {Provider: "host", Model: "model-1", ContextWindow: 200_000, MaxOutputTokens: 16_000},
			"m2": {Provider: "host", Model: "model-2", ContextWindow: 128_000, MaxOutputTokens: 8_000},
		},
		DefaultProfile: "m1",
	}
	client, err := core.New(core.Config{Workspace: ws, ProjectConfig: &project, ProtocolAdapters: modeladapters.Adapters()})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close(ctx)

	store, err := settings.Open(t.TempDir() + "/settings.db")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// Create Session A: m1, 512K context, 32K output, 75% compact, full-access permission.
	m := newTUIModel(client, nil, "")
	m.workspace = ws
	m.settingsStore = store
	if err := m.ensureSession(ctx); err != nil {
		t.Fatal(err)
	}
	sessA := m.sessionID
	winA, outA, thrA := int64(512_000), int64(32_000), 0.75
	on := true
	if err := m.selectModelAndBudget("m1", &winA, &outA, &on, &thrA); err != nil {
		t.Fatal(err)
	}
	m.setSessionPermission(core.PermissionFullAccess)

	// Start Session B: m2, 128K context, 8K output, 60% compact.
	m.startDraftSession()
	if err := m.ensureSession(ctx); err != nil {
		t.Fatal(err)
	}
	sessB := m.sessionID
	winB, outB, thrB := int64(128_000), int64(8_000), 0.60
	if err := m.selectModelAndBudget("m2", &winB, &outB, &on, &thrB); err != nil {
		t.Fatal(err)
	}

	// Re-open Session A -> it becomes the last opened session!
	if err := m.bindSessionRuntime(ctx, sessA); err != nil {
		t.Fatal(err)
	}
	if m.currentModelProfile != "m1" || m.sessionContextWindow == nil || *m.sessionContextWindow != 512_000 {
		t.Fatalf("Session A lost its own settings: model=%q ctx=%v", m.currentModelProfile, m.sessionContextWindow)
	}

	// New session C must inherit Session A's model & budget, NOT Session B's, and NOT full-access!
	m.startDraftSession()
	if m.currentModelProfile != "m1" {
		t.Fatalf("Session C model = %q, want m1 (last opened Session A)", m.currentModelProfile)
	}
	if m.sessionContextWindow == nil || *m.sessionContextWindow != 512_000 {
		t.Fatalf("Session C context = %v, want 512000", m.sessionContextWindow)
	}
	if m.sessionMaxOutputTokens == nil || *m.sessionMaxOutputTokens != 32_000 {
		t.Fatalf("Session C maxOutput = %v, want 32000", m.sessionMaxOutputTokens)
	}
	if m.sessionAutoCompactThreshold == nil || *m.sessionAutoCompactThreshold != 0.75 {
		t.Fatalf("Session C compact = %v, want 0.75", m.sessionAutoCompactThreshold)
	}
	if m.permissionMode == core.PermissionFullAccess {
		t.Fatal("new session C must NOT inherit full-access permission from Session A")
	}

	// Session B stays untouched with its own saved preferences.
	savedB, err := client.GetSession(ctx, sessB)
	if err != nil {
		t.Fatal(err)
	}
	if savedB.Settings.ModelProfile != "m2" || savedB.Settings.ContextWindow == nil || *savedB.Settings.ContextWindow != 128_000 {
		t.Fatalf("Session B settings were mutated: %+v", savedB.Settings)
	}
}

func TestParseTokenCountExactFormats(t *testing.T) {
	valid := []struct {
		raw  string
		want int64
	}{
		{"1.5M", 1_500_000},
		{"2.5m", 2_500_000},
		{"0.5M", 500_000},
		{"128.5K", 128_500},
		{"200,000", 200_000},
		{"1_500_000", 1_500_000},
		{"4M", 4_000_000},
		{"256000", 256_000},
	}
	for _, tc := range valid {
		got, ok := parseTokenCount(tc.raw)
		if !ok || got != tc.want {
			t.Errorf("parseTokenCount(%q) = (%d, %v), want (%d, true)", tc.raw, got, ok, tc.want)
		}
	}
	invalid := []string{"", "0", "0M", "-1K", "+1K", "1.5", ".K", "1..2M", "1e5", "200M", "abc"}
	for _, raw := range invalid {
		if got, ok := parseTokenCount(raw); ok {
			t.Errorf("parseTokenCount(%q) = (%d, true), want invalid", raw, got)
		}
	}
}

func TestModelSliderExactValueKeyboardMouseAndPaste(t *testing.T) {
	project := core.DefaultProjectConfig()
	project.Models = model.Config{
		Providers: map[string]model.ProviderConfig{
			"gpt": {Protocol: "responses", BaseURL: "https://example.invalid"},
		},
		Profiles: map[string]model.ModelProfile{
			"sol": {Provider: "gpt", Model: "gpt-6.2-sol", ContextWindow: 272_000, MaxOutputTokens: 16_000},
		},
		DefaultProfile: "sol",
	}
	client, err := core.New(core.Config{Workspace: t.TempDir(), ProjectConfig: &project, ProtocolAdapters: modeladapters.Adapters()})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close(context.Background())

	m := newTUIModel(client, nil, "")
	m.width, m.height = 96, 30
	m.handleSlashCommand("/model")
	p := m.modals.model
	if p == nil || !p.withBudget || !p.inModels {
		t.Fatalf("expected /model picker with budget sliders, got %+v", p)
	}

	view := ansi.Strip(renderModelPicker(m, 80))
	if !strings.Contains(view, "[Auto (272K)]") {
		t.Fatalf("expected Auto with current capacity: %s", view)
	}
	m.Update(keyPress(tea.KeyTab, ""))
	m.Update(keyPress('e', "e"))
	if !p.editingCustom || p.customText != "" {
		t.Fatal("Auto should not pre-fill an explicit value")
	}
	m.Update(keyPress(tea.KeyEsc, ""))
	m.Update(keyPress('0', "0"))
	if p.contextWindow != nil {
		t.Fatalf("expected 0 to reset Context slider to Auto (nil), got %v", p.contextWindow)
	}
	if autoView := ansi.Strip(renderModelPicker(m, 80)); !strings.Contains(autoView, "[Auto (272K)]") {
		t.Fatalf("expected [Auto (272K)] after pressing 0:\n%s", autoView)
	}
	// Press 'e' on Auto -> empty pre-fill.
	m.Update(keyPress('e', "e"))
	if !p.editingCustom || p.customText != "" {
		t.Fatalf("expected e on Auto Context to open empty edit, got editing=%v text=%q", p.editingCustom, p.customText)
	}
	// Invalid input keeps edit mode open and preserves text.
	for _, ch := range "abc" {
		m.Update(keyPress(ch, string(ch)))
	}
	m.Update(keyPress(tea.KeyEnter, ""))
	if !p.editingCustom || p.customText != "abc" || p.budgetErr == "" {
		t.Fatalf("invalid input should keep editingCustom=true and preserve text, got editing=%v text=%q err=%q", p.editingCustom, p.customText, p.budgetErr)
	}
	// Ctrl+U clears, type 1.5M + Enter commits.
	m.Update(keyPress(0, "ctrl+u"))
	if p.customText != "" {
		t.Fatalf("ctrl+u should clear customText, got %q", p.customText)
	}
	for _, ch := range "1.5M" {
		m.Update(keyPress(ch, string(ch)))
	}
	m.Update(keyPress(tea.KeyEnter, ""))
	if p.editingCustom || p.contextWindow == nil || *p.contextWindow != 1_500_000 {
		t.Fatalf("expected 1.5M commit, got editing=%v ctx=%v err=%q", p.editingCustom, p.contextWindow, p.budgetErr)
	}

	// Pressing 'e' when a value is set pre-fills it (1500K).
	m.Update(keyPress('e', "e"))
	if !p.editingCustom || p.customText != formatTokenCount(1_500_000) {
		t.Fatalf("expected e to pre-fill %q, got editing=%v text=%q", formatTokenCount(1_500_000), p.editingCustom, p.customText)
	}
	// Valid Tab commits and advances focus to Output (2).
	m.Update(keyPress(0, "ctrl+u"))
	for _, ch := range "512K" {
		m.Update(keyPress(ch, string(ch)))
	}
	m.Update(keyPress(tea.KeyTab, ""))
	if p.editingCustom || p.focus != 2 || p.contextWindow == nil || *p.contextWindow != 512_000 {
		t.Fatalf("Tab should commit 512K and advance to Output(2), got editing=%v focus=%d ctx=%v", p.editingCustom, p.focus, p.contextWindow)
	}

	// Mouse click on the value box (right of track) enters editingCustom for that slider.
	m.updateLayout()
	lines, startY, _ := m.overlayGeometry()
	ctxRow, outRow := -1, -1
	var ctxDrag, outDrag *sliderDragState
	for i, line := range lines {
		d := m.sliderRegionOnRow(line)
		if d == nil {
			continue
		}
		if d.id == "model:context" {
			ctxRow, ctxDrag = startY+i, d
		}
		if d.id == "model:output" {
			outRow, outDrag = startY+i, d
		}
	}
	if ctxRow < 0 || outRow < 0 {
		t.Fatalf("could not locate context/output slider rows in:\n%s", strings.Join(lines, "\n"))
	}
	// Click right of track on Context value box.
	m.Update(tea.MouseClickMsg{Button: tea.MouseLeft, X: ctxDrag.colEnd + 3, Y: ctxRow})
	if !p.editingCustom || p.focus != 1 || p.customText != "512K" {
		t.Fatalf("click value box should open pre-filled Context edit, got editing=%v focus=%d text=%q", p.editingCustom, p.focus, p.customText)
	}
	// Click left label on Output row focuses Output without leaving sliders.
	m.Update(tea.MouseClickMsg{Button: tea.MouseLeft, X: max(0, outDrag.colStart-3), Y: outRow})
	if p.focus != 2 || p.editingCustom {
		t.Fatalf("click left label should focus Output slider, got focus=%d editing=%v", p.focus, p.editingCustom)
	}
	// Switch back to Context and paste "2.5M" then Enter.
	m.Update(tea.MouseClickMsg{Button: tea.MouseLeft, X: max(0, ctxDrag.colStart-3), Y: ctxRow})
	m.Update(tea.PasteMsg{Content: "2.5M"})
	if !p.editingCustom || p.customText != "2.5M" {
		t.Fatalf("paste on Context slider got editing=%v text=%q", p.editingCustom, p.customText)
	}
	m.Update(keyPress(tea.KeyEnter, ""))
	if p.editingCustom || p.contextWindow == nil || *p.contextWindow != 2_500_000 {
		t.Fatalf("paste commit expected 2500000, got editing=%v ctx=%v err=%q", p.editingCustom, p.contextWindow, p.budgetErr)
	}
}

func TestModelSelectionFillsBuiltInContextWindowInsteadOfStaleOneM(t *testing.T) {
	ctx := context.Background()
	project := core.DefaultProjectConfig()
	project.Models = model.Config{
		Providers: map[string]model.ProviderConfig{
			"gpt": {Protocol: "responses", BaseURL: "https://example.invalid"},
		},
		Profiles: map[string]model.ModelProfile{
			"big":   {Provider: "gpt", Model: "big-model", ContextWindow: 1_000_000, MaxOutputTokens: 32_000},
			"small": {Provider: "gpt", Model: "small-model", ContextWindow: 272_000, MaxOutputTokens: 16_000},
		},
		DefaultProfile: "big",
	}
	client, err := core.New(core.Config{Workspace: t.TempDir(), ProjectConfig: &project, ProtocolAdapters: modeladapters.Adapters()})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close(ctx)

	m := newTUIModel(client, nil, "")
	m.width, m.height = 96, 30
	if err := m.ensureSession(ctx); err != nil {
		t.Fatal(err)
	}
	defer m.runtime.Close(ctx)
	if err := m.selectModelAndBudget("big", nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	m.handleSlashCommand("/model")
	p := m.modals.model
	if p == nil || !p.inModels {
		t.Fatalf("expected /model picker in models list, got %+v", p)
	}
	p.setSliderValue(1, 512_000) // touch slider on "big"
	m.Update(keyPress(tea.KeyDown, ""))
	opt, ok := p.highlightedOption()
	if !ok || opt.Profile != "small" {
		t.Fatalf("expected highlighted model small, got %+v ok=%v", opt, ok)
	}
	if p.contextWindow != nil || p.maxOutputTokens != nil {
		t.Fatal("Auto became an explicit override")
	}
	m.Update(keyPress(tea.KeyEnter, ""))
	if m.sessionContextWindow != nil || m.sessionMaxOutputTokens != nil || m.usage.contextWindow != 272_000 {
		t.Fatalf("small model Auto: %d", m.usage.contextWindow)
	}
	m.handleSlashCommand("/model big")
	if m.sessionContextWindow != nil || m.sessionMaxOutputTokens != nil || m.usage.contextWindow != 1_000_000 {
		t.Fatalf("big model Auto: %d", m.usage.contextWindow)
	}

}

func TestGoalSliderExactValueKeyboardMouseAndPaste(t *testing.T) {
	m := newTUIModel(nil, nil, "goal-exact")
	m.width, m.height = 96, 30
	m.modals.open()
	m.modals.goal = &goalModalState{focus: 1}
	m.updateLayout()

	// Create mode: click on [Off] value box opens editingBudgetRaw.
	lines, startY, _ := m.overlayGeometry()
	row := -1
	var drag *sliderDragState
	for i, line := range lines {
		if d := m.sliderRegionOnRow(line); d != nil && d.id == "goal:budget" {
			row, drag = startY+i, d
			break
		}
	}
	if row < 0 || drag == nil {
		t.Fatalf("could not locate goal budget slider in:\n%s", strings.Join(lines, "\n"))
	}
	m.Update(tea.MouseClickMsg{Button: tea.MouseLeft, X: drag.colEnd + 3, Y: row})
	if !m.modals.goal.editingBudgetRaw {
		t.Fatal("clicking [Off] value box in /goal create mode should open editingBudgetRaw")
	}
	m.Update(tea.PasteMsg{Content: "1.5M"})
	m.Update(keyPress(tea.KeyEnter, ""))
	if m.modals.goal.editingBudgetRaw || m.modals.goal.budgetTokens != 1_500_000 {
		t.Fatalf("expected create-mode budget 1500000, got editing=%v tokens=%d notice=%q", m.modals.goal.editingBudgetRaw, m.modals.goal.budgetTokens, m.modals.goal.notice)
	}

	// Manage mode: open budget editor, press 'e', verify pre-fill, click value box, paste 2.5M.
	budget := int64(250_000)
	m.run.goal = &goals.Goal{Objective: "ship", Status: goals.StatusPaused, TokenBudget: &budget}
	m.modals.goal = &goalModalState{editingBudget: true, budgetTokens: budget}
	m.updateLayout()
	m.Update(keyPress('e', "e"))
	if !m.modals.goal.editingBudgetRaw || m.modals.goal.budgetInput != "250K" {
		t.Fatalf("expected manage-mode e to pre-fill 250K, got editing=%v input=%q", m.modals.goal.editingBudgetRaw, m.modals.goal.budgetInput)
	}
	m.Update(keyPress(0, "ctrl+u"))
	m.Update(tea.PasteMsg{Content: "2.5M"})
	m.Update(keyPress(tea.KeyEnter, ""))
	if m.modals.goal.editingBudgetRaw || m.modals.goal.budgetTokens != 2_500_000 {
		t.Fatalf("expected manage-mode budget 2500000, got editing=%v tokens=%d notice=%q", m.modals.goal.editingBudgetRaw, m.modals.goal.budgetTokens, m.modals.goal.notice)
	}
	// Click value box in manage mode also opens exact edit.
	m.updateLayout()
	lines, startY, _ = m.overlayGeometry()
	row, drag = -1, nil
	for i, line := range lines {
		if d := m.sliderRegionOnRow(line); d != nil && d.id == "goal:budget" {
			row, drag = startY+i, d
			break
		}
	}
	if row < 0 || drag == nil {
		t.Fatalf("could not locate manage-mode goal slider")
	}
	m.Update(tea.MouseClickMsg{Button: tea.MouseLeft, X: drag.colEnd + 3, Y: row})
	if !m.modals.goal.editingBudgetRaw {
		t.Fatal("clicking value box in manage-mode /goal should open editingBudgetRaw")
	}
}

func TestOrchestratorSliderPasteAndExactDecimal(t *testing.T) {
	m := newTUIModel(nil, nil, "orch-exact")
	m.width, m.height = 96, 30
	p := &orchestratorPicker{
		row:     orchestratorRowPlanning,
		field:   orchestratorFieldContext,
		editing: orchestratorEditText,
	}
	m.orchestratorPicker = p
	m.updateLayout()

	m.Update(tea.PasteMsg{Content: "2.5M"})
	if p.text != "2.5M" {
		t.Fatalf("expected paste to populate orchestrator text, got %q", p.text)
	}
	m.Update(keyPress(tea.KeyEnter, ""))
	if p.editing != orchestratorEditNone {
		t.Fatalf("expected Enter to commit decimal 2.5M, got editing=%d err=%q", p.editing, p.err)
	}
	if p.draft.Planning.ContextWindow == nil || *p.draft.Planning.ContextWindow != 2_500_000 {
		t.Fatalf("expected planning context window 2500000, got %v", p.draft.Planning.ContextWindow)
	}
}
