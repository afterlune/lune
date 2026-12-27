package app

import (
	"io"
	"testing"
	"unicode/utf16"

	xwindows "github.com/charmbracelet/x/windows"
	"golang.org/x/sys/windows"
)

func TestConsoleInputUnicodeAndVT(t *testing.T) {
	var r consoleInput
	for _, ch := range "中文" {
		r.key(xwindows.KeyEventRecord{Char: ch, KeyDown: true, RepeatCount: 1})
		r.key(xwindows.KeyEventRecord{Char: ch, RepeatCount: 1})
	}
	hi, lo := utf16.EncodeRune('𠀀')
	r.key(xwindows.KeyEventRecord{Char: hi, VirtualKeyCode: xwindows.VK_MENU, RepeatCount: 1})
	if r.buf.String() != "中文" {
		t.Fatal("duplicate text or premature surrogate decoding")
	}
	r.key(xwindows.KeyEventRecord{Char: lo, VirtualKeyCode: xwindows.VK_MENU, RepeatCount: 1})
	r.key(xwindows.KeyEventRecord{Char: '字', KeyDown: true, RepeatCount: 2})
	for _, ch := range "\x1b[D\r\x03" {
		r.key(xwindows.KeyEventRecord{Char: ch, KeyDown: true, RepeatCount: 1})
	}
	if r.buf.String() != "中文𠀀字字\x1b[D\r\x03" {
		t.Fatal("wrong console input")
	}
}

func TestConsoleInputCancel(t *testing.T) {
	r, err := newTerminalReader()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	// An input event and cancellation can be pending together on exit.
	r.stdin, err = windows.CreateEvent(nil, 1, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(r.stdin)
	if !r.Cancel() {
		t.Fatal("failed to signal cancellation")
	}
	if n, err := r.Read(make([]byte, 16)); n != 0 || err != io.EOF {
		t.Fatalf("read after cancel: n=%d err=%v", n, err)
	}
}
