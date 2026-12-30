package tui

import (
	"context"
	modeladapters "github.com/afterlune/lune/app/adapters/model"
	"github.com/afterlune/lune/app/internal/settings"
	"slices"
	"testing"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
)

func TestFastCommandFollowsActiveProfileAndPersistsDraftChoice(t *testing.T) {
	project := core.DefaultProjectConfig()
	project.Models = model.Config{
		Providers: map[string]model.ProviderConfig{
			"gpt":      {Protocol: "responses", BaseURL: "https://api.openai.com/v1"},
			"deepseek": {Protocol: "responses", BaseURL: "https://api.deepseek.com"},
		},
		Profiles: map[string]model.ModelProfile{
			"gpt":      {Provider: "gpt", Model: "gpt-6.2-sol"},
			"deepseek": {Provider: "deepseek", Model: "deepseek-chat"},
		},
		DefaultProfile: "deepseek",
	}
	client, err := core.New(core.Config{Workspace: t.TempDir(), ProjectConfig: &project, ProtocolAdapters: modeladapters.Adapters()})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	defer client.Close(ctx)
	m := newTUIModel(client, nil, "")
	hasCompletion := func() bool {
		return slices.ContainsFunc(m.commandsForAutocomplete("/fa"), func(item AutocompleteItem) bool {
			return item.Command == "/fast"
		})
	}
	if hasCompletion() {
		t.Fatal("Fast is suggested for DeepSeek")
	}
	m.handleSlashCommand("/help")
	if m.modals.help == nil {
		t.Fatal("expected /help to open command palette")
	}
	for _, item := range m.modals.help.items {
		if item.Name == "/fast" {
			t.Fatal("Fast is shown in help for DeepSeek")
		}
	}
	m.modals.close()
	m.handleSlashCommand("/model gpt")
	if !hasCompletion() {
		t.Fatal("Fast is missing for the configured GPT profile")
	}
	path := t.TempDir() + "/settings.db"
	first, err := settings.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := settings.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	m.settingsStore = first
	prefs, _ := second.WorkspaceDefaults(m.workspace, false)
	if err := prefs.SetEffort("low"); err != nil {
		t.Fatal(err)
	}
	if err := prefs.SelectModel("deepseek"); err != nil {
		t.Fatal(err)
	}
	m.handleSlashCommand("/fast on")
	pref, err := second.LastSessionSettings(m.workspace)
	if err != nil || pref.ModelProfile != "deepseek" || pref.ReasoningEffort != "low" || pref.FastProfile != "" {
		t.Errorf("old Fast selection overwrote newer defaults: %+v, %v", pref, err)
	}
	if err := m.ensureSession(ctx); err != nil {
		t.Fatal(err)
	}
	saved, err := client.GetSession(ctx, m.sessionID)
	if err != nil || !saved.Settings.FastMode {
		t.Fatalf("Fast was not applied to the draft session: %v", err)
	}
	// A different client changed this very session while the old picker was open.
	if _, err := settings.ApplyModelProfile(ctx, client, m.sessionID, "deepseek"); err != nil {
		t.Fatal(err)
	}
	m.handleSlashCommand("/fast on")
	stale, err := client.GetSession(ctx, m.sessionID)
	if err != nil || stale.Settings.FastMode || stale.Settings.ModelProfile != "deepseek" {
		t.Fatal("stale Fast crossed a model change", err)
	}
	m.handleSlashCommand("/model deepseek")
	saved, err = client.GetSession(ctx, m.sessionID)
	if err != nil || saved.Settings.FastMode || hasCompletion() {
		t.Fatalf("Fast remained enabled or visible after switching: %v", err)
	}
}
