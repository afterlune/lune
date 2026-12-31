package tui

import (
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/charmbracelet/x/term"
)

const maxTerminalTitleRunes = 240

// synchronizedTerminalFile serializes Bubble Tea rendering and terminal-title
// writes while preserving the file interface Bubble Tea uses to detect a TTY.
// The wrapped file is borrowed from the caller, so Close intentionally does
// not close it.
type synchronizedTerminalFile struct {
	term.File
	mu sync.Mutex
}

func (f *synchronizedTerminalFile) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.File.Write(p)
}

func (f *synchronizedTerminalFile) Close() error {
	return nil
}

type terminalTitleManager struct {
	output  io.Writer
	mu      sync.Mutex
	last    string
	current terminalTitle
	timer   *time.Timer
}

func prepareTerminalOutput(output io.Writer, attached bool) (io.Writer, *terminalTitleManager) {
	file, ok := output.(term.File)
	if ok && term.IsTerminal(file.Fd()) {
		output = &synchronizedTerminalFile{File: file}
	} else if !attached {
		return output, nil
	}
	// An attached client owns the TTY. Its service stream already serializes
	// writes and forwards terminal controls alongside rendered frames.
	return output, &terminalTitleManager{output: output}
}

// Only this display snapshot crosses into the timer callback. The Bubble Tea
// model stays on the update goroutine and title ticks never redraw the screen.
type terminalTitle struct {
	label      string
	started    time.Time
	compacting bool
	until      time.Time
}

const titleFrame = 250 * time.Millisecond

func (m *tuiModel) desiredTerminalTitle() terminalTitle {
	label := strings.TrimSpace(m.sessionTitle)
	if label == "" {
		label = deriveSessionTitleFromEntries(m.entries)
	}
	label = sanitizeTerminalTitle(label)
	if label == "" || label == "<untitled>" {
		label = "Lune"
	}
	if workspace := workspaceDirectoryName(m.workspace); workspace != "" {
		label += " | " + workspace
	}
	switch {
	case m.activeApproval != nil:
		return terminalTitle{label: "⚿ Approve · " + label}
	case m.activeQuestion != nil || m.activePlanReview != nil:
		return terminalTitle{label: "? Input · " + label}
	case m.autoRetrying():
		return terminalTitle{label: label, until: m.activeRecovery.RetryNotBefore}
	case m.activeRecovery != nil || m.activeToolRecovery != nil:
		return terminalTitle{label: "! Recovery · " + label}
	case m.usage.compacting:
		return terminalTitle{label: label, started: m.usage.compactionStartedAt, compacting: true}
	case m.run.processing:
		if m.run.taskStartedAt.IsZero() {
			// Admission can precede the first task-start event.
			return terminalTitle{label: "⠋ 00:00 · " + label}
		}
		return terminalTitle{label: label, started: m.run.taskStartedAt}
	case m.hasPausedTask():
		return terminalTitle{label: "Ⅱ Paused · " + label}
	default:
		return terminalTitle{label: label}
	}
}

func (t terminalTitle) at(now time.Time) string {
	if !t.until.IsZero() {
		seconds := max(0, int(t.until.Sub(now).Round(time.Second)/time.Second))
		return fmt.Sprintf("↻ %02d:%02d · %s", seconds/60, seconds%60, t.label)
	}
	if t.started.IsZero() {
		if t.compacting {
			return "↻ " + t.label
		}
		return t.label
	}
	elapsed := max(0, now.Sub(t.started))
	frames := []rune("⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏")
	marker := frames[(elapsed/titleFrame)%time.Duration(len(frames))]
	if t.compacting {
		marker = '↻'
	}
	secs := int64(elapsed / time.Second)
	clock := fmt.Sprintf("%02d:%02d", secs/60%60, secs%60)
	if secs >= 3600 {
		clock = fmt.Sprintf("%d:%s", secs/3600, clock)
	}
	return fmt.Sprintf("%c %s · %s", marker, clock, t.label)
}

func (m *terminalTitleManager) Set(title terminalTitle) error {
	if m == nil || m.output == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if title == m.current && m.last != "" {
		return nil
	}
	m.stopTimer()
	m.current = title
	if err := m.writeTitle(title.at(time.Now())); err != nil {
		m.current = terminalTitle{}
		return err
	}
	if !title.started.IsZero() || !title.until.IsZero() {
		interval := titleFrame
		if title.compacting || !title.until.IsZero() {
			interval = time.Second
		}
		var timer *time.Timer
		// Stop cannot retract a callback that is already waiting for the lock.
		timer = time.AfterFunc(interval, func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.timer != timer {
				return
			}
			if err := m.writeTitle(title.at(time.Now())); err != nil {
				slog.Debug("failed to refresh terminal title", "error", err)
			}
			timer.Reset(interval)
		})
		m.timer = timer
	}
	return nil
}

func (m *terminalTitleManager) stopTimer() {
	if m.timer != nil {
		m.timer.Stop()
		m.timer = nil
	}
}

func (m *terminalTitleManager) writeTitle(title string) error {
	title = sanitizeTerminalTitle(title)
	if title == "" || title == m.last {
		return nil
	}
	if _, err := io.WriteString(m.output, "\x1b]0;"+title+"\x07"); err != nil {
		return err
	}
	m.last = title
	return nil
}

// Notify writes a terminal bell so that a user who switched windows notices
// that the TUI needs attention. Writes share the renderer mutex, so the bell
// never interleaves with Bubble Tea output.
func (m *terminalTitleManager) Notify() error {
	if m == nil || m.output == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	_, err := io.WriteString(m.output, "\a")
	return err
}

func (m *terminalTitleManager) Clear() error {
	if m == nil || m.output == nil {
		return nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopTimer()
	m.current = terminalTitle{}
	if m.last == "" {
		return nil
	}
	if _, err := io.WriteString(m.output, "\x1b]0;\x07"); err != nil {
		return err
	}
	m.last = ""
	return nil
}

func (m *tuiModel) syncTerminalTitle() {
	if m.terminalTitle == nil {
		return
	}
	if err := m.terminalTitle.Set(m.desiredTerminalTitle()); err != nil {
		slog.Debug("failed to update terminal title", "error", err)
	}
}

func sanitizeTerminalTitle(title string) string {
	var cleaned strings.Builder
	cleaned.Grow(min(len(title), maxTerminalTitleRunes))
	chars := 0
	pendingSpace := false

	for _, r := range title {
		if unicode.IsSpace(r) {
			pendingSpace = cleaned.Len() > 0
			continue
		}
		if unicode.IsControl(r) {
			continue
		}
		if pendingSpace && chars < maxTerminalTitleRunes {
			cleaned.WriteByte(' ')
			chars++
		}
		pendingSpace = false
		if chars >= maxTerminalTitleRunes {
			break
		}
		cleaned.WriteRune(r)
		chars++
	}
	return strings.TrimSpace(cleaned.String())
}
