package tui

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	core "github.com/afterlune/lune/app/internal/host"
)

func TestTerminalPermissionsFollowSession(t *testing.T) {
	ctx := context.Background()
	client := newLazySessionTestCore(t)
	initial := client.PermissionMode()
	m := newTUIModel(client, nil, "")
	m.handleSlashCommand("/permissions full-access")
	if sessionCount(t, client) != 0 {
		t.Fatal("draft created a session")
	}
	if err := m.ensureSession(ctx); err != nil {
		t.Fatal(err)
	}
	first := m.sessionID
	m.startDraftSession()
	if m.permissionMode != core.PermissionWorkspace {
		t.Fatal("permission leaked to new session")
	}
	if err := m.ensureSession(ctx); err != nil {
		t.Fatal(err)
	}
	second := m.sessionID
	m.openPermissionPicker()
	m.modals.permission.Selected = indexOfPermissionMode(core.PermissionReadOnly)
	m.handleProfilePickerKeyPress("enter")
	for _, id := range []string{first, second, first} {
		want := core.PermissionFullAccess
		if id == second {
			want = core.PermissionReadOnly
		}
		if err := m.bindSessionRuntime(ctx, id); err != nil {
			t.Fatal(err)
		}
		if m.permissionMode != want || newTUIModel(client, nil, id).permissionMode != want || client.PermissionMode() != initial {
			t.Fatalf("session %s mode %s, registry %s", id, m.permissionMode, client.PermissionMode())
		}
	}
	m.startDraftSession()
	missing := newTUIModel(client, nil, "missing")
	before := missing.permissionMode
	missing.handleSlashCommand("/permissions full-access")
	if missing.permissionMode != before || !strings.Contains(lastEntryText(missing), "Failed") {
		t.Fatal("failed permission save changed mode")
	}
}

func TestRewindSearchConfirmAndStaleHistory(t *testing.T) {
	ctx := context.Background()
	client := newLazySessionTestCore(t)
	raw := json.RawMessage(`[
{"type":"message","role":"user","content":"one"},
{"type":"message","role":"assistant","content":"answer"},
{"type":"message","role":"user","content":"重复\n多行"},
{"type":"message","role":"assistant","content":"two"},
{"type":"message","role":"user","content":"重复\n多行"},
{"type":"message","role":"user","content":"last"}
]`)
	s, err := client.CreateSession(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	m := newTUIModel(client, nil, s.ID)
	m.width, m.height = 80, 26
	m.updateLayout()
	m.handleSlashCommand("/permissions read-only")
	s, err = client.GetSession(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	m.entries = nil
	m.handleSlashCommand("/rewind")
	if m.modals.active() != modalRewind || !strings.Contains(m.renderRewind(80), "#4  last") {
		t.Fatal("missing history from store")
	}
	key := func(code rune) { m.handleKeyPress(tea.KeyPressMsg{Code: code}) }
	m.Update(tea.PasteMsg{Content: "重复"})
	p := m.modals.rewind
	if len(p.matches) != 2 || p.matches[0] != 2 {
		t.Fatalf("search: %v", p.matches)
	}
	key(tea.KeyDown)
	key(tea.KeyEnter)
	if !p.confirm || !strings.Contains(m.renderRewind(80), "before #2") {
		t.Fatal("missing confirmation")
	}
	key(tea.KeyEsc)
	key(tea.KeyEsc)
	if got, err := client.GetSession(ctx, s.ID); err != nil || string(got.History) != string(s.History) {
		t.Fatal("cancel changed history")
	}
	m.handleSlashCommand("/rewind")
	key(tea.KeyEnd)
	key(tea.KeyUp)
	key(tea.KeyEnter)
	if _, err := client.RewindSession(ctx, s.ID, 1); err != nil {
		t.Fatal(err)
	}
	key(tea.KeyEnter)
	if !strings.Contains(lastEntryText(m), "history changed") {
		t.Fatal(lastEntryText(m))
	}
	m.usage.lastInputTokens = 90000
	m.handleSlashCommand("/rewind")
	key(tea.KeyDown)
	key(tea.KeyEnter)
	key(tea.KeyEnter)
	if m.input.composer.Value() != "重复\n多行" || len(m.input.history) != 1 || m.usage.usedContext() != 0 || m.permissionMode != core.PermissionReadOnly {
		t.Fatalf("draft=%q history=%v usage=%d", m.input.composer.Value(), m.input.history, m.usage.usedContext())
	}
	got, err := client.GetSession(ctx, s.ID)
	if err != nil || strings.Contains(string(got.History), "重复") || !strings.Contains(string(got.History), "answer") {
		t.Fatal(string(got.History), err)
	}
	m.handleSlashCommand("/rewind to 1")
	if len(m.input.history) != 0 || m.input.composer.Value() != "one" {
		t.Fatal("first turn not restored")
	}
}

func TestRewindNumericRestoresFirstRemovedPrompt(t *testing.T) {
	ctx := context.Background()
	client := newLazySessionTestCore(t)
	s, err := client.CreateSession(ctx, json.RawMessage(`[{"type":"message","role":"user","content":"one"},{"type":"message","role":"user","content":"two"},{"type":"message","role":"user","content":"three"}]`))
	if err != nil {
		t.Fatal(err)
	}
	m := newTUIModel(client, nil, s.ID)
	m.handleSlashCommand("/rewind 2")
	if m.input.composer.Value() != "two" {
		t.Fatalf("restored %q", m.input.composer.Value())
	}
}

func TestRewindLongHistoryKeyboardNavigation(t *testing.T) {
	client := newLazySessionTestCore(t)
	var raw []map[string]string
	for i := 0; i < 250; i++ {
		raw = append(raw, map[string]string{"type": "message", "role": "user", "content": "duplicate"})
	}
	raw[0]["content"] = strings.Repeat("开头\n", 40) + "末尾"
	data, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	s, err := client.CreateSession(context.Background(), data)
	if err != nil {
		t.Fatal(err)
	}
	m := newTUIModel(client, nil, s.ID)
	m.width, m.height = 50, 20
	m.handleSlashCommand("/rewind")
	p := m.modals.rewind
	key := func(code rune) { m.handleKeyPress(tea.KeyPressMsg{Code: code}) }
	key(tea.KeyPgDown)
	if p.selected != m.rewindRows() {
		t.Fatal("page", p.selected)
	}
	key(tea.KeyHome)
	if p.selected != 0 {
		t.Fatal("home", p.selected)
	}
	key(tea.KeyEnd)
	if p.selected != 249 {
		t.Fatal("end", p.selected)
	}
	key(tea.KeyEnter)
	key(tea.KeyEnd)
	if !strings.Contains(m.renderRewind(50), "末尾") {
		t.Fatal("long preview is truncated")
	}
	key(tea.KeyEnter)
	if m.input.composer.Value() != raw[0]["content"] {
		t.Fatal("draft is truncated")
	}
}
