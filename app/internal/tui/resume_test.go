package tui

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/settings"
	"github.com/charmbracelet/x/ansi"
)

func TestResumePickerScopes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	current, other := newTestCoreClient(t), newTestCoreClient(t)
	session, err := other.CreateSession(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	store, err := settings.OpenUser()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.TouchWorkspace(other.Workspace()); err != nil {
		t.Fatal(err)
	}
	store.Close()
	m := newTUIModel(current, nil, "")
	m.handleSlashCommand("/resume")
	if !m.modals.sessions.open || len(m.modals.sessions.items) != 0 {
		t.Fatal("empty picker unavailable")
	}
	_, load := m.handleSessionsModalKeyPress(tea.KeyPressMsg{}, "right")
	stale := load()
	_, load = m.handleSessionsModalKeyPress(tea.KeyPressMsg{}, "left")
	if load != nil {
		t.Fatal("cached tab was queried again")
	}
	m.Update(stale)
	if m.modals.sessions.all || len(m.modals.sessions.items) != 0 {
		t.Fatal("stale results replaced current scope")
	}
	_, load = m.handleSlashCommand("/resume --all")
	m.Update(load())
	if !strings.Contains(renderSessionsModal(m, 120), other.Workspace()) {
		t.Fatal("missing directory")
	}
	m.modals.sessions.filter = other.Workspace()
	m.filterSessions()
	if len(m.modals.sessions.filtered) != 1 {
		t.Fatal("path search failed")
	}
	m.handleSessionsModalKeyPress(tea.KeyPressMsg{}, "ctrl+d")
	if m.modals.sessions.confirmDelete {
		t.Fatal("cross-directory deletion enabled")
	}
	m.handleSessionsModalKeyPress(tea.KeyPressMsg{}, "enter")
	change := m.switchRequest
	if change == nil || change.To.Workspace != other.Workspace() || change.To.ID != session.ID || change.From.Workspace != current.Workspace() {
		t.Fatal(change)
	}
}

func TestStartupPickerAndCancellation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	p := &resumePicker{tuiModel: &tuiModel{workspace: t.TempDir()}, width: 96}
	p.Update(p.Init()())
	if !strings.Contains(p.View().Content, "All") {
		t.Fatal("missing scope switch")
	}
	_, load := p.Update(tea.KeyPressMsg{Code: tea.KeyRight})
	p.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	p.Update(load())
	if p.modals.sessions.open || p.switchRequest != nil {
		t.Fatal("reopened after cancellation")
	}
	m := &tuiModel{workspace: "here", sessionID: "duplicate"}
	m.modals.sessions = sessionsModalState{open: true, all: true, sessionList: sessionList{loaded: true, items: []core.Session{{ID: "duplicate", Workspace: "there"}}}}
	m.filterSessions()
	m.handleSessionsModalKeyPress(tea.KeyPressMsg{}, "enter")
	if m.switchRequest == nil || m.switchRequest.To.Workspace != "there" {
		t.Fatal("matched by id alone")
	}
}

func TestResumeStableLayout(t *testing.T) {
	now := time.Now()
	path := filepath.Join(t.TempDir(), strings.Repeat("目录", 40))
	items := make([]core.Session, 72)
	for i := range items {
		items[i] = core.Session{ID: fmt.Sprintf("hidden-id-%03d", i), Title: "标题\n" + strings.Repeat("中文", 35), Workspace: path, UpdatedAt: now.Add(-2 * time.Minute)}
	}
	m := &tuiModel{workspace: path}
	s := &m.modals.sessions
	s.open = true
	s.loaded = true
	for _, width := range []int{20, 36, 48, 80, 120} {
		for _, height := range []int{3, 5, 8, 10, 14, 35} {
			m.overlayMaxRows = height
			for _, n := range []int{0, 1, 72} {
				s.all = n != 1
				s.items = items[:n]
				s.index = max(0, n-1)
				m.filterSessions()
				view := ansi.Strip(renderSessionsModal(m, width))
				if lipgloss.Height(view) != min(14, height) || lipgloss.Width(view) > width {
					t.Fatalf("size %dx%d with %d sessions rendered %dx%d: %q", width, height, n, lipgloss.Width(view), lipgloss.Height(view), view)
				}
				if n > 0 && (!strings.Contains(view, "标题") || !strings.Contains(view, "2m") || !strings.Contains(view, "›")) {
					t.Fatalf("selected row lost %q", view)
				}
				for _, unwanted := range []string{"hidden-id", "Filter:", "type to filter", "navigate", "ago", "active"} {
					if strings.Contains(view, unwanted) {
						t.Fatalf("unexpected %s in %q", unwanted, view)
					}
				}
			}
		}
	}
}

func TestResumeCachedScopesKeepPositionAndFilter(t *testing.T) {
	m := newTUIModel(nil, nil, "")
	m.width, m.height = 90, 30
	s := &m.modals.sessions
	s.open, s.loaded = true, true
	s.items = []core.Session{{Title: "match A"}, {Title: "match B"}}
	s.index = 1
	s.filter = "match"
	m.filterSessions()
	m.updateLayout()
	before := m.viewport.Height()
	load := m.switchSessionScope()
	if load == nil || !strings.Contains(ansi.Strip(renderSessionsModal(m, 86)), "match B") {
		t.Fatal("old rows disappeared during loading")
	}
	m.handleSessionsModalKeyPress(tea.KeyPressMsg{}, "enter")
	if m.switchRequest != nil || !s.open {
		t.Fatal("accepted selection from previous scope")
	}
	if m.switchSessionScope() != nil || m.switchSessionScope() != nil {
		t.Fatal("duplicate query while loading")
	}
	if s.cancel == nil {
		t.Fatal("lost pending query")
	}
	m.sessionsLoaded(sessionsLoadedMsg{ctx: context.Background(), all: true, items: []core.Session{{Title: "match C"}, {Title: "match D"}, {Title: "match E"}}})
	s.index = 2
	for i := range 12 {
		if m.switchSessionScope() != nil {
			t.Fatal("cache miss")
		}
		if s.filter != "match" || s.index != 1+i%2 || m.viewport.Height() != before {
			t.Fatal("lost selection or moved transcript", s.index, m.viewport.Height(), before)
		}
	}
}
