package tui

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/afterlune/lune/app/extensions/subagent"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/modelauth"
	"github.com/charmbracelet/x/ansi"
)

func TestModelPickerContinuousScroll(t *testing.T) {
	var profiles []core.ModelOption
	for i := 0; i < 12; i++ {
		id := fmt.Sprintf("Model-%02d", i)
		profiles = append(profiles, core.ModelOption{Profile: id, Model: id, Provider: "test"})
	}
	p := newModelPicker(profiles, profiles[0].Profile)
	if !p.inModels {
		t.Fatal("single-provider model picker should open the model list directly")
	}
	for range 8 {
		p.key("down", 8)
	}
	view := ansi.Strip(p.render("Model", 72, 8))
	if p.modelTop != 1 || !strings.Contains(view, "Model-01") || !strings.Contains(view, "Model-08") || strings.Contains(view, "Model-00") {
		t.Fatalf("window jumped at row 9: %s", view)
	}
	p.key("up", 8)
	if p.modelTop != 1 {
		t.Fatal("moving within the visible list moved its top")
	}
	if id, _ := p.key("1", 8); id != "Model-01" {
		t.Fatalf("first visible shortcut selected %q", id)
	}
	p.key("end", 8)
	if p.row != 11 || p.modelTop != 4 {
		t.Fatalf("end: row=%d top=%d", p.row, p.modelTop)
	}
	p.key("down", 8)
	if p.row != 0 || p.modelTop != 0 {
		t.Fatalf("wrap down from end: row=%d top=%d", p.row, p.modelTop)
	}
	p.key("up", 8)
	if p.row != 11 || p.modelTop != 4 {
		t.Fatalf("wrap up from top: row=%d top=%d", p.row, p.modelTop)
	}
	p.key("home", 8)
	m := newTUIModel(nil, nil, "test")
	m.modals.model = p
	m.Update(tea.MouseWheelMsg{Button: tea.MouseWheelDown})
	if p.row != 1 || p.modelTop != 1 || m.scrolledUp {
		t.Fatalf("wheel: row=%d top=%d transcript=%v", p.row, p.modelTop, m.scrolledUp)
	}
	p.key("m", 8)
	if id, _ := p.key("enter", 8); id != "Model-00" {
		t.Fatalf("search did not reset scroll: %s", id)
	}
}

func TestModelPickerShowsOAuthNamesAndSelectsTheStoredProfile(t *testing.T) {
	manager := modelauth.New(nil)
	chatgpt := modelauth.Account{
		ID: "chatgpt-account-fingerprint", Kind: modelauth.ChatGPT, Connected: true,
		Selected: "gpt-6.2-sol", Models: []modelauth.Model{{ID: "gpt-6.2-sol", Name: "GPT-6.2 Sol"}},
	}
	openRouter := modelauth.Account{
		ID: "openrouter-account-fingerprint", Kind: modelauth.OpenRouter, Connected: true,
		Selected: "vendor/sonnet", Models: []modelauth.Model{{ID: "vendor/sonnet", Name: "Sonnet"}},
	}
	config := core.DefaultProjectConfig()
	manager.Apply(&config.Models, []modelauth.Account{chatgpt, openRouter}, false)
	client, err := core.New(core.Config{Workspace: t.TempDir(), ProjectConfig: &config,
		ProtocolAdapters: []model.ProtocolAdapter{manager.Adapter()}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close(context.Background()) })
	m := newTUIModel(client, nil, "")
	m.handleSlashCommand("/model")

	picker := ansi.Strip(renderModelPicker(m, 46))
	for _, expected := range []string{"ChatGPT", "OpenRouter"} {
		if !strings.Contains(picker, expected) {
			t.Errorf("picker does not show %q:\n%s", expected, picker)
		}
	}
	if strings.Contains(picker, "fingerprint") || strings.Contains(picker, chatgpt.ProfileID(chatgpt.Selected)) {
		t.Fatalf("picker shows an internal ID:\n%s", picker)
	}
	_, _ = m.Update(tea.KeyPressMsg(tea.Key{Code: tea.KeyDown}))
	_, _ = m.Update(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))
	models := ansi.Strip(renderModelPicker(m, 60))
	if !strings.Contains(models, "Sonnet") || strings.Contains(models, "balance") || strings.Contains(models, "fingerprint") {
		t.Fatal(models)
	}
	m.Update(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))
	if want := openRouter.ProfileID(openRouter.Selected); m.currentModelProfile != want {
		t.Fatalf("profile after selection = %q, want %q", m.currentModelProfile, want)
	}
	feedback := m.entries[len(m.entries)-1].Text
	if !strings.Contains(feedback, "Sonnet") || strings.Contains(feedback, "fingerprint") {
		t.Fatalf("selection feedback = %q", feedback)
	}
	if err := m.ensureSession(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.handleSlashCommand("/new")
	m.handleSlashCommand("/model")
	p := m.modals.model
	if p == nil || p.current != openRouter.ProfileID(openRouter.Selected) || p.groups[p.provider].name != "OpenRouter" {
		t.Fatal("new session lost the selected provider")
	}
	p.openProvider()
	if p.groups[p.provider].models[p.row].Profile != p.current {
		t.Fatal("picker lost the selected profile")
	}
}

func TestModelPickerOrdersOAuthModelsBySupplierCatalog(t *testing.T) {
	account := modelauth.Account{
		ID: "chatgpt-account", Kind: modelauth.ChatGPT,
		Models: []modelauth.Model{
			{ID: "gpt-6.2-sol", Name: "Sol"},
			{ID: "gpt-6.2-astra", Name: "Astra"},
			{ID: "gpt-6.1-terra", Name: "Terra"},
		},
	}
	config := core.DefaultProjectConfig()
	modelauth.New(nil).Apply(&config.Models, []modelauth.Account{account}, false)
	var profiles []core.ModelOption
	for _, id := range []string{"gpt-6.1-terra", "gpt-6.2-astra", "gpt-6.2-sol"} {
		item := config.Models.Profiles[account.ProfileID(id)]
		profiles = append(profiles, core.ModelOption{Profile: account.ProfileID(id), Provider: item.Provider, Model: id, CatalogOrder: item.CatalogOrder, DisplayName: item.DisplayName})
	}
	picker := newModelPicker(profiles, profiles[0].Profile)
	if !picker.inModels {
		t.Fatal("single-provider picker should open directly into models")
	}
	var got []string
	for _, p := range picker.groups[0].models {
		got = append(got, p.Model)
	}
	if !slices.Equal(got, []string{"gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.1-terra"}) || picker.row != 2 {
		t.Fatalf("models: %v, selected %d", got, picker.row)
	}
	for _, ch := range "astra" {
		picker.key(string(ch), 8)
	}
	if id, _ := picker.key("enter", 8); id != account.ProfileID("gpt-6.2-astra") {
		t.Fatalf("search returned %q", id)
	}
	if _, cancel := picker.key("left", 8); !cancel {
		t.Fatal("left on a single-provider picker should close instead of returning to a 1-row provider menu")
	}
}

func TestCleanModelNames(t *testing.T) {
	for _, label := range []string{"ChatGPT plan · GPT-6.2 Sol", "chatgpt_plan · GPT-6.2 Sol", "GPT-6.2 Sol"} {
		profile := core.ModelOption{Profile: "chatgpt:account:hash", Provider: "chatgpt:account", Model: "gpt-6.2-sol", DisplayName: label}
		if got := modelPickerLabel(profile); got != "GPT-6.2 Sol" {
			t.Fatalf("label %q", got)
		}
	}
}

func TestProviderPickerKeepsAccountAndProfileIdentity(t *testing.T) {
	profiles := []core.ModelOption{
		{Provider: "chatgpt:first-fingerprint", Profile: "chatgpt:first-fingerprint:hash", Model: "gpt-a", DisplayName: "ChatGPT plan · Alpha"},
		{Provider: "chatgpt:second-fingerprint", Profile: "chatgpt:second-fingerprint:hash", Model: "gpt-a", DisplayName: "chatgpt_plan · Alpha"},
		{Provider: "chatgpt:second-fingerprint", Profile: "chatgpt:second-fingerprint:hash2", Model: "gpt-b", DisplayName: "Alpha"},
	}
	p := newModelPicker(profiles, profiles[1].Profile)
	if p.provider != 1 || p.groups[0].name == p.groups[1].name {
		t.Fatal("accounts were merged")
	}
	p.key("enter", 2)
	if p.groups[1].labels[1] != "Alpha (2)" {
		t.Fatal("duplicate model name")
	}
	profiles[2].Profile = "changed"
	if id, _ := p.key("2", 2); id != "chatgpt:second-fingerprint:hash2" {
		t.Fatalf("selection changed after refresh: %s", id)
	}
	p.key("left", 2)
	if p.provider != 1 || p.inModels {
		t.Fatal("provider position lost")
	}
}

func TestOrchestratorSliderAndLabels(t *testing.T) {
	profile := core.ModelOption{Profile: "chatgpt:fingerprint:hash", Provider: "chatgpt:fingerprint", Model: "gpt-test", DisplayName: "ChatGPT plan · Tiny"}
	role := subagent.RoleModel{Profile: profile.Profile, Effort: "high"}
	p := &orchestratorPicker{profiles: []core.ModelOption{profile}, draft: subagent.OrchestratorSettings{Planning: role, Execution: role, Subagent: role}}
	m := newTUIModel(nil, nil, "")
	m.orchestratorPicker = p
	p.row, p.field = orchestratorRowPlanning, orchestratorFieldEffort
	m.activateOrchestrator()
	m.handleOrchestratorKey("right")
	if p.effort != 5 {
		t.Fatal("slider did not move to xhigh")
	}
	slider := ansi.Strip(renderOrchestrator(m, 76))
	if strings.Count(slider, "●") != 1 || strings.Count(slider, "○") != 7 {
		t.Fatalf("missing track: %s", slider)
	}
	p.editing = orchestratorEditNone
	for _, position := range [][2]int{
		{orchestratorRowPlanning, orchestratorFieldModel},
		{orchestratorRowExecution, orchestratorFieldContext},
		{orchestratorRowSubagent, orchestratorFieldCompact},
		{orchestratorRowPlanExecution, 0},
		{orchestratorRowAction, 0},
	} {
		p.row, p.field = position[0], position[1]
		for _, width := range []int{32, 76} {
			view := ansi.Strip(renderOrchestrator(m, width))
			if strings.Contains(view, "fingerprint") || strings.Contains(view, "ChatGPT plan") || strings.Contains(view, "hash") {
				t.Fatalf("metadata leaked: %s", view)
			}
			for _, line := range strings.Split(view, "\n") {
				if ansi.StringWidth(line) > width {
					t.Errorf("too wide at %d: %q", width, line)
				}
			}
		}
	}
}

func TestModelPickerWrapAround(t *testing.T) {
	var profiles []core.ModelOption
	for _, provider := range []string{"alpha", "beta", "gamma"} {
		for i := 0; i < 6; i++ {
			id := fmt.Sprintf("%s-model-%02d", provider, i)
			profiles = append(profiles, core.ModelOption{Profile: id, Model: id, Provider: provider})
		}
	}
	p := newModelPicker(profiles, profiles[0].Profile)

	// Provider list wraps from top to bottom and back to top.
	if len(p.groups) != 3 || p.provider != 0 {
		t.Fatalf("initial provider = %d of %d", p.provider, len(p.groups))
	}
	p.key("up", 8)
	if p.provider != 2 {
		t.Fatalf("provider wrap up = %d, want 2", p.provider)
	}
	p.key("down", 8)
	if p.provider != 0 {
		t.Fatalf("provider wrap down = %d, want 0", p.provider)
	}

	// Model list wraps cleanly across ctrl+p / ctrl+n and up / down.
	p.key("enter", 4)
	if p.row != 0 {
		t.Fatalf("initial model row = %d", p.row)
	}
	p.key("ctrl+p", 4)
	if p.row != 5 || p.modelTop != 2 {
		t.Fatalf("ctrl+p wrap up = (%d,%d), want (5,2)", p.row, p.modelTop)
	}
	p.key("ctrl+n", 4)
	if p.row != 0 || p.modelTop != 0 {
		t.Fatalf("ctrl+n wrap down = (%d,%d), want (0,0)", p.row, p.modelTop)
	}

	// Filtered list wraps across matching items only.
	p.key("0", 4)
	p.query = "03"
	p.row = 0
	p.key("up", 4)
	if p.row != 0 {
		t.Fatalf("single filtered match should wrap onto index 0, got %d", p.row)
	}
	p.query = "0"
	rows := p.rows()
	p.key("up", 4)
	if p.row != len(rows)-1 {
		t.Fatalf("filtered wrap up = %d, want %d", p.row, len(rows)-1)
	}
	p.key("down", 4)
	if p.row != 0 {
		t.Fatalf("filtered wrap down = %d, want 0", p.row)
	}
}
