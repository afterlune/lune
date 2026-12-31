package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestRecoveryPickerSession(t *testing.T) {
	client := newLazySessionTestCore(t)
	m := newTUIModel(client, nil, "")
	m.width, m.height = 90, 32
	m.handleSlashCommand("/recovery")
	if m.modals.active() != modalRecoveryPicker || m.modals.recovery.selected != 0 {
		t.Fatal("missing inherited selection")
	}
	m.handleKeyPress(tea.KeyPressMsg{Code: tea.KeyDown})
	if m.modals.recovery.selected != 1 {
		t.Fatal("down did not move")
	}
	m.handleKeyPress(tea.KeyPressMsg{Code: tea.KeyEsc})
	if m.recoveryMode != "" || m.modals.active() != modalNone || m.sessionID != "" {
		t.Fatal("cancel changed draft")
	}
	m.handleSlashCommand("/recovery")
	m.handleRecoveryPickerKey("5")
	if got := ansi.Strip(m.renderRecoveryPicker(38)); !strings.Contains(got, "repeat charges") {
		t.Fatalf("missing cost warning: %s", got)
	}
	m.handleRecoveryPickerKey("3")
	m.handleKeyPress(tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.recoveryMode != "safe" || m.sessionID != "" {
		t.Fatal("draft not updated")
	}
	if err := m.ensureSession(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer m.runtime.Close(t.Context())
	check := func(want string) {
		t.Helper()
		s, err := client.GetSession(t.Context(), m.sessionID)
		if err != nil || s.Settings.Recovery != want {
			t.Fatalf("stored mode %q, want %q, err %v", s.Settings.Recovery, want, err)
		}
	}
	check("safe")
	m.handleSlashCommand("/recovery auto")
	check("auto")
	m.handleSlashCommand("/recovery")
	if m.modals.recovery.selected != 3 {
		t.Fatal("current mode lost")
	}
	m.handleRecoveryPickerKey("1")
	m.handleRecoveryPickerKey("enter")
	check("")
}

func TestRecoveryPickerTask(t *testing.T) {
	m := newTUIModel(nil, nil, "")
	m.recoveryMode = "safe"
	m.activeRecovery = &ActiveRecovery{Mode: "auto"}
	m.handleSlashCommand("/recovery")
	m.handleRecoveryPickerKey("tab")
	if m.modals.recovery.task != m.activeRecovery {
		t.Fatal("task scope unavailable")
	}
	m.handleRecoveryPickerKey("5")
	m.handleRecoveryPickerKey("enter")
	if m.activeRecovery.Override != "persistent" || m.recoveryMode != "safe" {
		t.Fatal("wrong scope")
	}
	m.handleSlashCommand("/recovery task inherit")
	if m.activeRecovery.Override != "" {
		t.Fatal("task override not cleared")
	}
	m.handleSlashCommand("/recovery task")
	m.handleRecoveryPickerKey("5")
	m.activeRecovery = &ActiveRecovery{Mode: "auto"}
	m.handleRecoveryPickerKey("enter")
	if m.activeRecovery.Override != "" || m.recoveryMode != "safe" {
		t.Fatal("stale picker affected another request")
	}
}
