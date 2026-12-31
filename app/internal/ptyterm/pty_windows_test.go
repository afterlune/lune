package ptyterm

import (
	"bytes"
	"io"
	"slices"
	"testing"
	"time"
	"unicode/utf16"
)

func TestWindowsEnvironmentBlock(t *testing.T) {
	env := []string{"Z=last", "beta=中文🙂", "a=one=two", "EMPTY="}
	b, err := buildUTF16EnvBlock(env)
	if err != nil {
		t.Fatal(err)
	}
	want := utf16.Encode([]rune("a=one=two\x00beta=中文🙂\x00EMPTY=\x00Z=last\x00\x00"))
	if !slices.Equal(b, want) {
		t.Fatal("incorrect UTF-16 environment boundaries or order")
	}
	if b, err := buildUTF16EnvBlock(nil); err != nil || !slices.Equal(b, []uint16{0, 0}) {
		t.Fatal("empty environment needs two terminators")
	}
	if _, err := buildUTF16EnvBlock([]string{"A=bad\x00value"}); err == nil {
		t.Fatal("embedded terminator accepted")
	}
}

func TestWindowsConsoleResize(t *testing.T) {
	s, err := Open(Options{Shell: "cmd.exe", Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.Resize(92, 26); err != nil {
		t.Fatal(err)
	}
}

func TestWindowsShellEnvironmentAndExit(t *testing.T) {
	t.Setenv("LUNE_PTY_FIXTURE", "TERMINAL_OK")
	s, err := Open(Options{Shell: "cmd.exe", Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	output := make(chan bool, 1)
	go func() {
		buf := make([]byte, 2048)
		var text bytes.Buffer
		for text.Len() < 64<<10 {
			n, err := s.Read(buf)
			text.Write(buf[:n])
			if bytes.Contains(text.Bytes(), []byte("TERMINAL_OK")) {
				output <- true
				return
			}
			if err != nil {
				break
			}
		}
		output <- false
	}()
	if _, err := io.WriteString(s, "echo %LUNE_PTY_FIXTURE%\r"); err != nil {
		t.Fatal(err)
	}
	select {
	case ok := <-output:
		if !ok {
			t.Fatal("cmd did not read the supplied environment")
		}
	case <-time.After(12 * time.Second):
		t.Fatal("timed out waiting for cmd")
	}
	if _, err := io.WriteString(s, "exit 0\r"); err != nil {
		t.Fatal(err)
	}
	if code, err := s.Wait(); err != nil || code != 0 {
		t.Fatalf("shell exit %d: %v", code, err)
	}
}
