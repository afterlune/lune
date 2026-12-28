package tui

import (
	"github.com/charmbracelet/x/ansi"
	"slices"
	"testing"
	"time"
)

func TestSpinnerRotation(t *testing.T) {
	now := time.Unix(1, 0)
	s := spinnerState{words: defaultVerbs}
	if len(s.words) != 150 {
		t.Fatal(len(s.words))
	}
	for i := 0; i < 200; i++ {
		recent := slices.Clone(s.recent)
		s.advance(now, "a", func(n int) int { return i % n })
		if slices.Contains(recent, s.current) || s.next.Sub(now) < 5*time.Second || s.next.Sub(now) > 15*time.Second {
			t.Fatal(s.current, s.next)
		}
		s.advance(s.next.Add(-1), "a", func(int) int { t.Fatal("early redraw"); return 0 })
		now = s.next
	}
}
func TestSpinnerConfig(t *testing.T) {
	words := SpinnerVerbs{"replace", []string{" 炼丹…", "炼丹", "🌙", "  ", "\x1b[31m星星\x1b[0m"}}.words()
	if !slices.Equal(words, []string{"炼丹", "🌙", "星星"}) {
		t.Fatal(words)
	}
	if len((SpinnerVerbs{"append", words}).words()) != 153 || len((SpinnerVerbs{"replace", nil}).words()) != 150 {
		t.Fatal("fallback")
	}
	s := spinnerState{words: []string{"Fixed"}}
	s.advance(time.Now(), "a", func(int) int { return 0 })
	s.advance(s.next, "a", func(int) int { t.Fatal("fixed"); return 0 })
}
func TestSpinnerLifecycle(t *testing.T) {
	m := newTUIModel(nil, nil, "s")
	m.spinner.words = []string{"正在炼丹", "Moonwalking"}
	m.run.processing = true
	m.run.restoringSession = true
	m.syncSpinner(true)
	if m.spinner.current != "" {
		t.Fatal("replay")
	}
	m.run.restoringSession = false
	m.run.runningExecution = "one"
	m.syncSpinner(false)
	first := m.workingLabel(40)
	if first == "Working" || ansi.StringWidth(m.workingLabel(5)) > 5 {
		t.Fatal(first)
	}
	m.run.spinnerTools = map[string]string{"1": "read_file"}
	m.run.taskActivity = "Running command"
	if m.workingLabel(40) != first {
		t.Fatal("tool activity overrode atmospheric spinner")
	}
	m.run.spinnerTools = nil
	m.run.taskActivity = ""
	if m.workingLabel(40) != first {
		t.Fatal("redraw")
	}
	m.run.processing = false
	m.syncSpinner(false)
	m.run.processing = true
	m.run.runningExecution = "two"
	m.syncSpinner(false)
	if m.workingLabel(40) == first {
		t.Fatal("repeat")
	}
}
