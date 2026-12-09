package tui

import (
	"context"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	core "github.com/afterlune/lune/core"
	"github.com/afterlune/lune/core/model"
	"github.com/afterlune/lune/internal/modelauth"
	"github.com/charmbracelet/x/ansi"
)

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
	config.MCPServers = nil
	manager.Apply(&config.Models, []modelauth.Account{chatgpt, openRouter}, false)
	client, err := core.New(core.Config{Workspace: t.TempDir(), ProjectConfig: &config,
		ProtocolAdapters: []model.ProtocolAdapter{manager.Adapter()}, Memory: core.MemoryConfig{Disabled: true}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close(context.Background()) })
	m := newTUIModel(client, nil, "")
	m.handleSlashCommand("/model")

	picker := ansi.Strip(renderModelPicker(m, 46))
	for _, expected := range []string{"GPT-6.2-Sol", "Sonnet", "OpenRouter balance"} {
		if !strings.Contains(picker, expected) {
			t.Errorf("picker does not show %q:\n%s", expected, picker)
		}
	}
	if strings.Contains(picker, "fingerprint") || strings.Contains(picker, chatgpt.ProfileID(chatgpt.Selected)) {
		t.Fatalf("picker shows an internal ID:\n%s", picker)
	}
	_, _ = m.Update(tea.KeyPressMsg(tea.Key{Code: tea.KeyDown}))
	_, _ = m.Update(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))
	if want := openRouter.ProfileID(openRouter.Selected); m.pendingModelProfile != want {
		t.Fatalf("profile after selection = %q, want %q", m.pendingModelProfile, want)
	}
	feedback := m.entries[len(m.entries)-1].Text
	if !strings.Contains(feedback, "Sonnet") || strings.Contains(feedback, "fingerprint") {
		t.Fatalf("selection feedback = %q", feedback)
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
	profiles := []core.ModelOption{
		{Profile: account.ProfileID("gpt-6.1-terra"), Model: "gpt-6.1-terra"},
		{Profile: "manual", Model: "custom-model"},
		{Profile: account.ProfileID("gpt-6.2-astra"), Model: "gpt-6.2-astra"},
		{Profile: account.ProfileID("gpt-6.2-sol"), Model: "gpt-6.2-sol"},
	}
	picker := &ActiveModelPicker{Items: profiles, Selected: 0}
	m := newTUIModel(nil, nil, "test-sess")
	m.modals.model = picker
	m.applyModelCatalog(modelCatalogResult{picker: picker, accounts: []modelauth.Account{account}})

	var got []string
	for _, profile := range picker.Items {
		got = append(got, profile.Profile)
	}
	want := []string{
		account.ProfileID("gpt-6.2-sol"),
		account.ProfileID("gpt-6.2-astra"),
		account.ProfileID("gpt-6.1-terra"),
		"manual",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("profile order = %v, want supplier order %v", got, want)
	}
	if picker.Selected != 2 {
		t.Fatalf("selected index = %d, want current profile at index 2", picker.Selected)
	}
}

func TestChatGPTModelPickerLabelsUseShortModelNames(t *testing.T) {
	for modelID, want := range map[string]string{
		"gpt-6.2-sol":     "GPT-6.2-Sol",
		"gpt-6.2-astra":   "GPT-6.2-Astra",
		"gpt-6.1-terra":   "GPT-6.1-Terra",
		"gpt-6.1-terra-2": "GPT-6.1-Terra-2",
	} {
		profile := core.ModelOption{
			Profile: "chatgpt:account:hash", Provider: "chatgpt:account", Model: modelID,
			DisplayName: "ChatGPT plan · GPT display name",
		}
		if got := modelPickerLabel(profile); got != want {
			t.Errorf("label for %q = %q, want %q", modelID, got, want)
		}
	}
}
