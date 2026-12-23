package tui

import (
	"path/filepath"
	"testing"

	"github.com/afterlune/lune/app/internal/settings"
)

func TestApplyLastSessionDefaultsSeedsDraft(t *testing.T) {
	store, err := settings.Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.SaveLastSessionSettings("/work", settings.LastSessionSettings{
		ModelProfile: "chatgpt:acct:gpt-6", ReasoningEffort: "low", FastMode: true,
	}); err != nil {
		t.Fatal(err)
	}

	m := newTUIModel(nil, nil, "")
	m.workspace = "/work"
	m.settingsStore = store
	m.applyLastSessionDefaults()

	if m.reasoningEffort != "low" {
		t.Fatalf("reasoning effort = %q, want low", m.reasoningEffort)
	}
	if !m.fastMode {
		t.Fatal("fast mode was not inherited")
	}
	// A profile can only be inherited when the client can confirm it still exists.
	if m.pendingModelProfile != "" {
		t.Fatalf("profile inherited without a client: %q", m.pendingModelProfile)
	}
}

func TestApplyLastSessionDefaultsKeepsExplicitDraftChoice(t *testing.T) {
	store, err := settings.Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.SaveLastSessionSettings("/work", settings.LastSessionSettings{
		ModelProfile: "chatgpt:acct:gpt-6", ReasoningEffort: "low",
	}); err != nil {
		t.Fatal(err)
	}

	m := newTUIModel(nil, nil, "")
	m.workspace = "/work"
	m.settingsStore = store
	m.reasoningEffort = "high"
	m.applyLastSessionDefaults()
	if m.reasoningEffort != "high" {
		t.Fatalf("explicit effort overwritten: %q", m.reasoningEffort)
	}
}

func TestApplyLastSessionDefaultsLeavesBoundSessionAlone(t *testing.T) {
	store, err := settings.Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.SaveLastSessionSettings("/work", settings.LastSessionSettings{ReasoningEffort: "low"}); err != nil {
		t.Fatal(err)
	}

	m := newTUIModel(nil, nil, "existing-session")
	m.workspace = "/work"
	m.settingsStore = store
	m.applyLastSessionDefaults()
	if m.reasoningEffort == "low" {
		t.Fatal("a bound session must keep its own settings")
	}
}

func TestSaveLastSessionDefaultsRecordsCurrentChoices(t *testing.T) {
	store, err := settings.Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	m := newTUIModel(nil, nil, "")
	m.workspace = "/work"
	m.settingsStore = store
	m.currentModelProfile = "deepseek:flash"
	m.reasoningEffort = "xhigh"
	m.saveLastSessionDefaults()

	last, err := store.LastSessionSettings("/work")
	if err != nil {
		t.Fatal(err)
	}
	if last.ModelProfile != "deepseek:flash" || last.ReasoningEffort != "xhigh" {
		t.Fatalf("saved = %+v", last)
	}
}
