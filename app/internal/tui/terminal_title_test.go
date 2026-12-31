package tui

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
)

func TestTerminalTitleManagerWritesOSC0DeduplicatesAndClears(t *testing.T) {
	var output bytes.Buffer
	manager := &terminalTitleManager{output: &output}

	if err := manager.Set(terminalTitle{label: "总结一下当前项目 | lune"}); err != nil {
		t.Fatal(err)
	}
	first := "\x1b]0;总结一下当前项目 | lune\x07"
	if got := output.String(); got != first {
		t.Fatalf("unexpected title sequence: got %q, want %q", got, first)
	}

	if err := manager.Set(terminalTitle{label: "总结一下当前项目 | lune"}); err != nil {
		t.Fatal(err)
	}
	if got := output.String(); got != first {
		t.Fatalf("unchanged title was written again: %q", got)
	}

	if err := manager.Set(terminalTitle{label: "第二个会话 | lune"}); err != nil {
		t.Fatal(err)
	}
	if err := manager.Clear(); err != nil {
		t.Fatal(err)
	}
	want := first + "\x1b]0;第二个会话 | lune\x07\x1b]0;\x07"
	if got := output.String(); got != want {
		t.Fatalf("unexpected title update/clear sequence: got %q, want %q", got, want)
	}

	if err := manager.Clear(); err != nil {
		t.Fatal(err)
	}
	if got := output.String(); got != want {
		t.Fatalf("cleared title was written again: %q", got)
	}
}

func TestSanitizeTerminalTitle(t *testing.T) {
	got := sanitizeTerminalTitle("  项目\t | \nA\x1b]0;evil\x07 \u009d B  ")
	if want := "项目 | A]0;evil B"; got != want {
		t.Fatalf("unexpected sanitized title: got %q, want %q", got, want)
	}

	long := sanitizeTerminalTitle(strings.Repeat("界", maxTerminalTitleRunes+5))
	if got := len([]rune(long)); got != maxTerminalTitleRunes {
		t.Fatalf("title was not truncated by rune count: got %d runes, want %d", got, maxTerminalTitleRunes)
	}
}

func TestPrepareTerminalOutputSkipsNonTerminalWriters(t *testing.T) {
	output := &bytes.Buffer{}
	prepared, manager := prepareTerminalOutput(output, false)
	if manager != nil {
		t.Fatal("non-terminal writer received a terminal title manager")
	}
	if prepared != output {
		t.Fatal("non-terminal output writer was unexpectedly wrapped")
	}
}

func TestAttachedTerminalForwardsTitleAndBell(t *testing.T) {
	var output bytes.Buffer
	prepared, manager := prepareTerminalOutput(&output, true)
	if err := manager.Set(terminalTitle{label: "项目\n测试"}); err != nil {
		t.Fatal(err)
	}
	if _, err := prepared.Write([]byte("frame")); err != nil {
		t.Fatal(err)
	}
	if err := manager.Notify(); err != nil {
		t.Fatal(err)
	}
	if err := manager.Clear(); err != nil {
		t.Fatal(err)
	}
	if got := output.String(); got != "\x1b]0;项目 测试\x07frame\a\x1b]0;\x07" {
		t.Fatalf("unexpected terminal stream: %q", got)
	}
}

func TestUpdateSyncsChangedTerminalTitle(t *testing.T) {
	m := newTUIModel(nil, nil, "sess-1")
	m.workspace = filepath.Join(`D:\Git`, "lune")
	var output bytes.Buffer
	m.terminalTitle = &terminalTitleManager{output: &output}

	updated, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 36})
	m = updated.(*tuiModel)
	if got, want := output.String(), "\x1b]0;Lune | lune\x07"; got != want {
		t.Fatalf("initial title was not synchronized: got %q, want %q", got, want)
	}

	m.sessionTitle = "Refactor Architecture"
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 36})
	want := "\x1b]0;Lune | lune\x07\x1b]0;Refactor Architecture | lune\x07"
	if got := output.String(); got != want {
		t.Fatalf("changed title was not synchronized: got %q, want %q", got, want)
	}
}

func TestTerminalTitleUsesWorkspaceBasename(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	m := &tuiModel{workspace: filepath.Join(home, "code"), sessionTitle: "VS Code"}
	if got := m.desiredTerminalTitle().label; got != "VS Code | code" {
		t.Fatalf("home code title = %q", got)
	}
	m.workspace = filepath.Join(home, "code", "cntb")
	if got := m.desiredTerminalTitle().label; got != "VS Code | cntb" {
		t.Fatalf("project title = %q", got)
	}
}

func TestTerminalTitleClock(t *testing.T) {
	start := time.Now()
	title := terminalTitle{label: "任务 | lune", started: start}
	for elapsed, want := range map[time.Duration]string{
		-time.Second:                "⠋ 00:00",
		250 * time.Millisecond:      "⠙ 00:00",
		500 * time.Millisecond:      "⠹ 00:00",
		2500 * time.Millisecond:     "⠋ 00:02",
		time.Minute:                 "⠋ 01:00",
		time.Hour + 155*time.Second: "⠋ 1:02:35",
	} {
		if got := title.at(start.Add(elapsed)); got != want+" · 任务 | lune" {
			t.Errorf("%v: %q", elapsed, got)
		}
	}
}

func TestTerminalTitleTimerLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		manager := &terminalTitleManager{output: &out}
		m := &tuiModel{terminalTitle: manager, sessionTitle: "任务", workspace: "demo"}
		m.run.processing = true
		m.run.taskStartedAt = time.Now()
		check := func(want string) {
			t.Helper()
			synctest.Wait()
			manager.mu.Lock()
			defer manager.mu.Unlock()
			if want != "" {
				want = "\x1b]0;" + want + "\a"
			}
			if got := out.String(); got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
			out.Reset()
		}
		m.syncTerminalTitle()
		check("⠋ 00:00 · 任务 | demo")
		time.Sleep(200 * time.Millisecond)
		m.syncTerminalTitle()
		check("")
		time.Sleep(50 * time.Millisecond)
		check("⠙ 00:00 · 任务 | demo")
		m.activeQuestion = &ActiveQuestion{}
		m.syncTerminalTitle()
		time.Sleep(time.Second)
		check("? Input · 任务 | demo")
		m.activeQuestion = nil
		m.activeToolRecovery = &ActiveToolRecovery{}
		m.syncTerminalTitle()
		check("! Recovery · 任务 | demo")
		m.activeToolRecovery = nil
		m.usage.beginCompaction("task", time.Now())
		m.syncTerminalTitle()
		check("↻ 00:00 · 任务 | demo")
		time.Sleep(time.Second)
		check("↻ 00:01 · 任务 | demo")
		m.usage.compacting = false
		m.syncTerminalTitle()
		check("⠏ 00:02 · 任务 | demo")
		m.run.processing = false
		m.syncTerminalTitle()
		time.Sleep(time.Second)
		check("任务 | demo")
		if manager.timer != nil {
			t.Fatal("idle title timer still active")
		}
		m.run.processing = true
		m.syncTerminalTitle()
		check("⠸ 00:03 · 任务 | demo")
		if err := manager.Clear(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		if out.String() != "\x1b]0;\a" {
			t.Fatalf("late update after clear: %q", out.String())
		}
	})
}
