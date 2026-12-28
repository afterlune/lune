package tui

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
)

func TestClipboardFallsBackToOSC52(t *testing.T) {
	const text = "中文 hello\n\x1b]52;c;other\x07"
	unavailable := errors.New("no clipboard")
	var out bytes.Buffer
	failed := func(string) error { return unavailable }
	via, err := writeClipboardWith(failed, &out, false, text)
	if err != nil || !via {
		t.Fatalf("terminal fallback: via=%t err=%v", via, err)
	}
	want := "\x1b]52;c;" + base64.StdEncoding.EncodeToString([]byte(text)) + "\x07"
	if out.String() != want {
		t.Fatal("wrong OSC 52 payload")
	}
	out.Reset()
	via, err = writeClipboardWith(func(string) error { return nil }, &out, false, text)
	if err != nil || via || out.Len() != 0 {
		t.Fatal("native copy also used terminal")
	}
	via, err = writeClipboardWith(failed, nil, false, text)
	if !errors.Is(err, unavailable) || via {
		t.Fatal("missing terminal hid clipboard failure")
	}
	via, err = writeClipboardWith(func(string) error { t.Fatal("remote copy wrote server clipboard"); return nil }, &out, true, text)
	if err != nil || !via || out.String() != want {
		t.Fatal("SSH copy did not reach terminal")
	}
	if _, err := writeClipboardWith(func(string) error { t.Fatal("no SSH terminal, wrote server clipboard"); return nil }, nil, true, text); err == nil {
		t.Fatal("missing SSH terminal was not reported")
	}

}

func TestSharedClipboardRoutesOnlyToClient(t *testing.T) {
	m := newTUIModel(nil, nil, "copy")
	var sent []string
	m.input.clipboardWriter = clipboardWriter(nil, func(text string) error { sent = append(sent, text); return nil })
	m.copyTextToClipboard("selected\x00 text")
	m.copyTextToClipboard("\x00")
	if len(sent) != 1 || sent[0] != "selected text" || m.input.copyFeedbackError || !strings.Contains(m.input.copyFeedback, "Sent 13 chars") {
		t.Fatal("clipboard was not forwarded correctly")
	}
	m.input.clipboardWriter = clipboardWriter(nil, func(string) error { return errors.New("disconnected") })
	m.copyTextToClipboard("next")
	if !m.input.copyFeedbackError {
		t.Fatal("lost connection was reported as success")
	}
}

func TestSanitizeClipboardTextRemovesNUL(t *testing.T) {
	if got, want := sanitizeClipboardText("before\x00TOKEN_0\x00after"), "beforeTOKEN_0after"; got != want {
		t.Fatalf("sanitizeClipboardText() = %q, want %q", got, want)
	}
	if got, want := sanitizeClipboardText("计划内容和 `code`"), "计划内容和 `code`"; got != want {
		t.Fatalf("sanitizeClipboardText changed ordinary text: got %q, want %q", got, want)
	}
}

func TestClipboardCopyFeedbackReportsSuccessAndFailure(t *testing.T) {
	m := newTUIModel(nil, nil, "test-sess")
	successText := func(count int) string { return fmt.Sprintf("Copied %d chars", count) }
	var copied string
	m.input.clipboardWriter = func(text string) (bool, error) { copied = text; return false, nil }
	m.copyTextToClipboardAs("hello", successText)
	if copied != "hello" || m.input.copyFeedbackError || m.input.copyFeedback != "Copied 5 chars" {
		t.Fatalf("success copy = %q, error=%t, feedback=%q", copied, m.input.copyFeedbackError, m.input.copyFeedback)
	}

	wantErr := errors.New("clipboard unavailable")
	m.input.clipboardWriter = func(string) (bool, error) { return false, wantErr }
	m.copyTextToClipboardAs("hello", successText)
	if !m.input.copyFeedbackError || !strings.Contains(m.input.copyFeedback, wantErr.Error()) || strings.Contains(m.input.copyFeedback, "Copied") {
		t.Fatalf("failed copy feedback = %q, error=%t", m.input.copyFeedback, m.input.copyFeedbackError)
	}
}

func TestClipboardFeedbackErrorUsesWarningMarkerInModal(t *testing.T) {
	m := newTUIModel(nil, nil, "test-sess")
	m.modals.toolPager.open = true
	m.entries = []TranscriptEntry{{Kind: KindTool, ToolName: "read", ToolOutput: "contents"}}
	m.input.copyFeedback = "Copy failed: clipboard unavailable"
	m.input.copyFeedbackError = true
	m.input.copyFeedbackExpiresAt = time.Now().Add(time.Second)
	got := ansi.Strip(renderToolPagerModal(m, 80))
	if !strings.Contains(got, "! Copy failed: clipboard unavailable") || strings.Contains(got, "✓ Copy failed:") {
		t.Fatalf("modal copy feedback = %q, want warning marker rather than success check", got)
	}
}

func TestOlderClipboardTimerDoesNotClearNewFeedback(t *testing.T) {
	m := newTUIModel(nil, nil, "test-sess")
	oldExpiry := time.Now().Add(-time.Second)
	newExpiry := time.Now().Add(time.Second)
	m.input.copyFeedback = "Copied newer text"
	m.input.copyFeedbackExpiresAt = newExpiry
	m.input.copyFeedbackError = true

	mod, _ := m.Update(clearCopyFeedbackMsg{at: oldExpiry})
	m = mod.(*tuiModel)
	if m.input.copyFeedback != "Copied newer text" || !m.input.copyFeedbackError || !m.input.copyFeedbackExpiresAt.Equal(newExpiry) {
		t.Fatalf("old timer cleared newer feedback: text=%q error=%t expires=%v", m.input.copyFeedback, m.input.copyFeedbackError, m.input.copyFeedbackExpiresAt)
	}
}
