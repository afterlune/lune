package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func TestReadDirectorySortedPages(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	reg, err := NewDefaultRegistry(root)
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	read := func(raw string) string {
		res := reg.Run(t.Context(), "read_file", json.RawMessage(raw))
		if res.Err != nil {
			t.Fatal(res.Err)
		}
		return res.Output
	}
	if out := read(`{"path":"sub"}`); !strings.Contains(out, "Directory is empty.") {
		t.Fatal(out)
	}
	for i := 0; i < 650; i++ {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("entry-%04d", i)), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "hidden"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if out := read(`{"path":".","limit":2}`); !strings.HasPrefix(out, "file\tentry-0000\nfile\tentry-0001\n") || !strings.Contains(out, "next_start_line=3; more=true") {
		t.Fatal(out)
	}
	if out := read(`{"path":".","start_line":650}`); !strings.HasPrefix(out, "file\tentry-0649\ndirectory\tsub\n") || strings.Contains(out, "hidden") || !strings.Contains(out, "more=false") {
		t.Fatal(out)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := (ReadFileTool{Workspace: root}).Run(ctx, json.RawMessage(`{"path":"."}`)); !errors.Is(got.Err, context.Canceled) {
		t.Fatal(got.Err)
	}
}

func TestDirectoryPageBounds(t *testing.T) {
	reader := ReadFileTool{Workspace: t.TempDir()}
	for _, raw := range []string{`{"path":".","start_line":0}`, `{"path":".","limit":0}`, `{"path":".","limit":501}`, `{"path":""}`, `{}`} {
		if res := reader.Run(t.Context(), json.RawMessage(raw)); res.Err == nil {
			t.Errorf("invalid request accepted: %s", raw)
		}
	}
}

func TestSearchBeyondDirectoryReadBudget(t *testing.T) {
	root := t.TempDir()
	for i := 0; i <= maxDirectoryEntries; i++ {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("f%05d.txt", i)), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	reg, err := NewDefaultRegistry(root, RegistryOptions{CommandExecutor: DirectCommandExecutor{}, AllowLocalCommands: true})
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	out := reg.Run(t.Context(), "read_file", json.RawMessage(`{"path":"."}`))
	if out.Err != nil || !strings.Contains(out.Output, "scan_limited=true") {
		t.Fatalf("expected bounded directory, err=%v", out.Err)
	}
	args := json.RawMessage(`{"command":"rg --files -g '*.txt' | wc -l"}`)
	if _, relevant, err := reg.InstructionDirectoriesForCall(t.Context(), "command", args); relevant || err != nil {
		t.Fatalf("unexpected recursive preflight: %v %v", relevant, err)
	}
	if runtime.GOOS == "windows" {
		t.Skip("Linux/macOS search command")
	}
	if _, err := exec.LookPath("rg"); err != nil {
		t.Skip("rg unavailable")
	}
	out = reg.Run(t.Context(), "command", args)
	if out.Err != nil || strings.TrimSpace(commandText(t, out.Output)) != strconv.Itoa(maxDirectoryEntries+1) {
		t.Fatalf("command search: %v %q", out.Err, out.Output)
	}
}
