package terminal

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestDataFrames(t *testing.T) {
	c := Conn{out: bufio.NewScanner(strings.NewReader("{\"type\":\"data\",\"data\":\"YXNk\"}\n{\"type\":\"exit\"}\n"))}
	var dst [2]byte
	if n, err := c.Read(dst[:]); n != 2 || err != nil || string(dst[:]) != "as" {
		t.Fatal(n, err)
	}
	if n, err := c.Read(dst[:]); n != 1 || err != nil || string(dst[:n]) != "d" {
		t.Fatal(n, err)
	}
	if _, err := c.Read(dst[:]); err != io.EOF {
		t.Fatal(err)
	}
}

func TestShellLifetime(t *testing.T) {
	dir := os.Getenv("LUNE_TEST_BIN")
	if dir == "" {
		t.Skip("set LUNE_TEST_BIN to the directory of built helpers")
	}
	helper := "lune-pty"
	if runtime.GOOS == "windows" {
		helper += ".exe"
	} else {
		t.Setenv("SHELL", "/bin/sh")
	}
	cwd := t.TempDir()
	t.Setenv("HOME", cwd)
	c, err := Open(filepath.Join(dir, helper), cwd)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Resize(96, 23); err != nil {
		t.Fatal(err)
	}
	command := "echo LUNE_''PTY_OK\r"
	if runtime.GOOS == "windows" {
		command = "Write-Output ('LUNE_' + 'PTY_OK')\r"
	}
	if _, err := io.WriteString(c, command); err != nil {
		t.Fatal(err)
	}
	read := make(chan bool, 1)
	go func() {
		var text strings.Builder
		b := make([]byte, 512)
		for text.Len() < 64*1024 {
			n, err := c.Read(b)
			text.Write(b[:n])
			if strings.Contains(text.String(), "LUNE_PTY_OK") {
				read <- true
				return
			}
			if err != nil {
				break
			}
		}
		read <- false
	}()
	select {
	case ok := <-read:
		if !ok {
			t.Fatal("missing terminal output")
		}
	case <-time.After(12 * time.Second):
		t.Fatal("PTY timeout")
	}
	c.Close()
	select {
	case <-c.child.Done:
	case <-time.After(4 * time.Second):
		t.Fatal("orphaned shell helper")
	}
}
