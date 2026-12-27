package app

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"unicode/utf16"
	"unicode/utf8"

	xwindows "github.com/charmbracelet/x/windows"
	"golang.org/x/sys/windows"
)

// Bubble Tea renders into the service pipe, so it cannot set the mode on
// the actual console. Its incremental cursor moves require LF to preserve X.
func prepareTerminalOutput(out *os.File) (func(), error) {
	h := windows.Handle(out.Fd())
	var saved uint32
	if err := windows.GetConsoleMode(h, &saved); err != nil {
		return nil, fmt.Errorf("read terminal output mode: %w", err)
	}
	mode := saved | windows.ENABLE_PROCESSED_OUTPUT | windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING | windows.DISABLE_NEWLINE_AUTO_RETURN
	if err := windows.SetConsoleMode(h, mode); err != nil {
		return nil, fmt.Errorf("set terminal output mode: %w", err)
	}
	return func() { _ = windows.SetConsoleMode(h, saved) }, nil
}

// MakeRaw enables VT input. ReadConsoleInputW preserves the UTF-16 units of
// both committed IME text and VT sequences, independent of the console code page.
type consoleInput struct {
	stdin, stop windows.Handle
	buf         bytes.Buffer
	high        rune
}

func newTerminalReader() (*consoleInput, error) {
	stop, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return nil, err
	}
	return &consoleInput{stdin: windows.Handle(os.Stdin.Fd()), stop: stop}, nil
}

func (r *consoleInput) Cancel() bool { return windows.SetEvent(r.stop) == nil }
func (r *consoleInput) Close() error { return windows.CloseHandle(r.stop) }

func (r *consoleInput) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	var records [256]xwindows.InputRecord
	for r.buf.Len() == 0 {
		// Prefer cancellation even when more keystrokes are queued.
		ready, err := windows.WaitForMultipleObjects([]windows.Handle{r.stop, r.stdin}, false, windows.INFINITE)
		if err != nil {
			return 0, err
		}
		if ready == windows.WAIT_OBJECT_0 {
			return 0, io.EOF
		}
		var n uint32
		if err := xwindows.ReadConsoleInput(r.stdin, &records[0], uint32(len(records)), &n); err != nil {
			return 0, err
		}
		for _, record := range records[:n] {
			if record.EventType == xwindows.KEY_EVENT {
				r.key(record.KeyEvent())
			}
		}
	}
	return r.buf.Read(p)
}

func (r *consoleInput) key(key xwindows.KeyEventRecord) {
	// ConPTY can commit Unicode text as Alt key-up records without a
	// corresponding key-down. Other releases duplicate the key-down text.
	if key.Char == 0 || (!key.KeyDown && key.VirtualKeyCode != xwindows.VK_MENU) {
		return
	}
	for range key.RepeatCount {
		ch := key.Char
		// A supplementary character can span two console reads.
		if r.high != 0 {
			decoded := utf16.DecodeRune(r.high, ch)
			r.high = 0
			r.buf.WriteRune(decoded)
			if decoded != utf8.RuneError {
				continue
			}
		}
		if ch >= 0xd800 && ch <= 0xdbff {
			r.high = ch
		} else {
			r.buf.WriteRune(ch)
		}
	}
}
