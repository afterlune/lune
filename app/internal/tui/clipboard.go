package tui

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/atotto/clipboard"
	"github.com/charmbracelet/x/ansi"
)

func sanitizeClipboardText(text string) string {
	return strings.ReplaceAll(text, "\x00", "")
}

// WriteClipboard runs in the process attached to the user's terminal.
// Over SSH, a working native clipboard can belong to the wrong computer.
func WriteClipboard(out io.Writer, text string) (viaTerminal bool, err error) {
	remote := os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_TTY") != "" || os.Getenv("SSH_CLIENT") != ""
	return writeClipboardWith(clipboard.WriteAll, out, remote, text)
}

func writeClipboardWith(native func(string) error, out io.Writer, remote bool, text string) (bool, error) {
	if !remote {
		err := native(text)
		if err == nil || out == nil {
			return false, err
		}
	}
	if out == nil {
		return false, errors.New("terminal clipboard unavailable")
	}
	seq := ansi.SetSystemClipboard(text)
	n, err := io.WriteString(out, seq)
	if err == nil && n != len(seq) {
		err = io.ErrShortWrite
	}
	return err == nil, err
}

// A shared TUI may only forward text to the client that selected it.
func clipboardWriter(out io.Writer, forward func(string) error) func(string) (bool, error) {
	if forward != nil {
		return func(text string) (bool, error) { return true, forward(text) }
	}
	return func(text string) (bool, error) { return WriteClipboard(out, text) }
}

func (m *tuiModel) copyTextToClipboard(text string) tea.Cmd {
	return m.copyTextToClipboardAs(text, func(count int) string { return fmt.Sprintf("Copied %d chars to host clipboard", count) })
}

func (m *tuiModel) copyTextToClipboardAs(text string, successMessage func(int) string) tea.Cmd {
	cleaned := sanitizeClipboardText(text)
	if cleaned == "" {
		return nil
	}
	var viaTerminal bool
	var err error
	if m.input.clipboardWriter == nil {
		err = errors.New("clipboard output unavailable")
	} else {
		viaTerminal, err = m.input.clipboardWriter(cleaned)
	}
	m.input.copyFeedbackError = err != nil
	if err != nil {
		m.input.copyFeedback = "Copy failed: " + err.Error()
	} else if viaTerminal {
		// OSC 52 is one-way. A successful write cannot confirm a paste.
		m.input.copyFeedback = fmt.Sprintf("Sent %d chars to terminal for copying", utf8.RuneCountInString(cleaned))
	} else {
		m.input.copyFeedback = successMessage(utf8.RuneCountInString(cleaned))
	}
	m.input.copyFeedbackExpiresAt = time.Now().Add(3 * time.Second)
	expiresAt := m.input.copyFeedbackExpiresAt
	return tea.Tick(3*time.Second, func(t time.Time) tea.Msg {
		return clearCopyFeedbackMsg{at: expiresAt}
	})
}
