package tui

import (
	"context"
	"path/filepath"
	"testing"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/settings"
)

func TestApplyLastSessionDefaultsSeedsDraft(t *testing.T) {
	store, err := settings.Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	prefs, _ := store.WorkspaceDefaults("/work", false)
	if err := prefs.SelectModel("chatgpt:acct:gpt-6"); err != nil {
		t.Fatal(err)
	}
	if err := prefs.SetEffort("low"); err != nil {
		t.Fatal(err)
	}
	if err := prefs.SetFast("chatgpt:acct:gpt-6", "", true); err != nil {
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
	if m.currentModelProfile != "" {
		t.Fatalf("profile inherited without a client: %q", m.currentModelProfile)
	}
}

func TestApplyLastSessionDefaultsKeepsExplicitDraftChoice(t *testing.T) {
	store, err := settings.Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	prefs, _ := store.WorkspaceDefaults("/work", false)
	if err := prefs.SetEffort("low"); err != nil {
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
	prefs, _ := store.WorkspaceDefaults("/work", false)
	if err := prefs.SetEffort("low"); err != nil {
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
	m.remember(func(p settings.WorkspaceDefaults) error { return p.SelectModel(m.currentModelProfile) })
	m.remember(func(p settings.WorkspaceDefaults) error { return p.SetEffort(m.reasoningEffort) })

	last, err := store.LastSessionSettings("/work")
	if err != nil {
		t.Fatal(err)
	}
	if last.ModelProfile != "deepseek:flash" || last.ReasoningEffort != "xhigh" {
		t.Fatalf("saved = %+v", last)
	}
}

func TestNewSessionCarriesBoundModelAndEffortWithoutPermissions(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	client := newLazySessionTestCore(t)
	ctx := t.Context()
	m := newTUIModel(client, nil, "")
	store, err := settings.Open(filepath.Join(t.TempDir(), "preferences.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	m.settingsStore = store
	defer func() {
		if m.runtime != nil {
			m.runtime.Close(context.Background())
		}
	}()
	if err := m.ensureSession(ctx); err != nil {
		t.Fatal(err)
	}
	m.handleSlashCommand("/model fast")
	m.handleSlashCommand("/effort low")
	m.savePermissionPair(core.PermissionFullAccess, core.PermissionFullAccess, true, true)
	first := m.sessionID
	for range 2 {
		m.handleSlashCommand("/new")
		if m.sessionID != "" || m.runtime != nil || sessionCount(t, client) != 1 {
			t.Fatal("/new created a session before first input")
		}
		if m.activeProfile() != "fast" || m.currentReasoningEffort() != "low" {
			t.Fatalf("draft model=%q effort=%q", m.activeProfile(), m.currentReasoningEffort())
		}
		if m.permissionMode != core.PermissionWorkspace || m.planPermission != core.PermissionWorkspace {
			t.Fatal("/new inherited permissions")
		}
	}
	m.handleSlashCommand("/model")
	if p := m.modals.model; p == nil || p.current != "fast" {
		t.Fatal("model picker lost selection")
	}
	m.modals.close()
	if err := m.ensureSession(ctx); err != nil {
		t.Fatal(err)
	}
	second, err := client.GetSession(ctx, m.sessionID)
	if err != nil || second.ID == first || second.Settings.ModelProfile != "fast" || second.Settings.ReasoningEffort != "low" {
		t.Fatalf("new session settings=%+v err=%v", second.Settings, err)
	}
	normal, plan := settings.PermissionPresets(second.Settings)
	if normal != core.PermissionWorkspace || plan != core.PermissionWorkspace {
		t.Fatal("new session persisted previous permissions")
	}
	fresh := newTUIModel(client, nil, "")
	fresh.settingsStore = store
	fresh.applyLastSessionDefaults()
	if fresh.activeProfile() != "fast" || fresh.currentReasoningEffort() != "low" {
		t.Fatalf("restart model=%q effort=%q", fresh.activeProfile(), fresh.currentReasoningEffort())
	}
}

func TestAutoSurvivesDraftAndReopen(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c := newLazySessionTestCore(t)
	s, err := settings.Open(filepath.Join(t.TempDir(), "prefs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	m := newTUIModel(c, nil, "")
	m.settingsStore = s
	m.handleSlashCommand("/effort auto")
	next := newTUIModel(c, nil, "")
	next.settingsStore = s
	next.applyLastSessionDefaults()
	if next.reasoningEffort != "" {
		t.Fatal("draft lost Auto")
	}
	if err := next.ensureSession(t.Context()); err != nil {
		t.Fatal(err)
	}
	id := next.sessionID
	if err := next.runtime.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	current := newTUIModel(c, nil, "")
	if err := current.bindSessionRuntime(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	defer current.runtime.Close(context.Background())
	saved, err := c.GetSession(t.Context(), id)
	if err != nil || saved.Settings.ReasoningEffort != "" || current.currentReasoningEffortLabel() != "Auto" {
		t.Fatal("reopen overwrote Auto", err)
	}
}
