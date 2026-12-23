package tui

import (
	modeladapters "github.com/afterlune/lune/app/adapters/model"
	"context"
	"slices"
	"strings"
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
	if strings.Contains(m.entries[len(m.entries)-1].Text, "/fast") {
		t.Fatal("Fast is shown in help for DeepSeek")
	}
	m.handleSlashCommand("/model gpt")
	if !hasCompletion() {
		t.Fatal("Fast is missing for the configured GPT profile")
	}
	m.handleSlashCommand("/fast on")
	if err := m.ensureSession(ctx); err != nil {
		t.Fatal(err)
	}
	saved, err := client.GetSession(ctx, m.sessionID)
	if err != nil || !saved.Settings.FastMode {
		t.Fatalf("Fast was not applied to the draft session: %v", err)
	}
	m.handleSlashCommand("/model deepseek")
	saved, err = client.GetSession(ctx, m.sessionID)
	if err != nil || saved.Settings.FastMode || hasCompletion() {
		t.Fatalf("Fast remained enabled or visible after switching: %v", err)
	}
}
