package app

import (
	"bytes"
	"io"
	"os"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/charmbracelet/x/term"
	xwindows "github.com/charmbracelet/x/windows"
	"golang.org/x/sys/windows"
)

// Bubble Tea configures the real output file. Read committed input as
// UTF-16 console events regardless of the active Windows code page.
func prepareTUIInput(in io.Reader, out io.Writer) (io.Reader, func(), error) {
	if in != os.Stdin || out != os.Stdout || !useTUI(os.Stdin, os.Stdout) {
		return in, func() {}, nil
	}
	state, err := term.MakeRaw(os.Stdin.Fd())
	if err != nil {
		return nil, nil, err
	}
	var mode uint32
	handle := windows.Handle(os.Stdin.Fd())
	if err = windows.GetConsoleMode(handle, &mode); err == nil {
		err = windows.SetConsoleMode(handle, mode|windows.ENABLE_WINDOW_INPUT)
	}
	if err != nil {
		_ = term.Restore(os.Stdin.Fd(), state)
		return nil, nil, err
	}
	reader, err := newTerminalReader()
	if err != nil {
		_ = term.Restore(os.Stdin.Fd(), state)
		return nil, nil, err
	}
	return reader, func() { reader.Cancel(); reader.Close(); _ = term.Restore(os.Stdin.Fd(), state) }, nil
}

// MakeRaw enables VT input. ReadConsoleInputW preserves the UTF-16 units of
// both committed IME text and VT sequences, independent of the console code page.
type consoleInput struct {
	resize      func(int, int)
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

func (r *consoleInput) OnResize(fn func(int, int)) { r.resize = fn }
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
			if record.EventType == xwindows.WINDOW_BUFFER_SIZE_EVENT && r.resize != nil {
				size := record.WindowBufferSizeEvent().Size
				if size.X > 0 && size.Y > 0 {
					r.resize(int(size.X), int(size.Y))
				}
			}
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
