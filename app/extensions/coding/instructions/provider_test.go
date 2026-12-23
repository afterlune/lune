package instructions

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/extensions/coding/tools"
)

func TestProviderDiscoversRootAndScopedAgentsMD(t *testing.T) {
	ws := t.TempDir()
	sub := filepath.Join(ws, "pkg")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte("root rules"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "AGENTS.md"), []byte("pkg rules"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "main.go"), []byte("package pkg\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ts, err := tools.NewToolset(tools.ToolsetOptions{Workspace: ws})
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close(context.Background())

	p := NewProvider(ts)
	initial, err := p.LoadInstructions(context.Background(), core.InstructionLoadRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(initial) != 1 || !strings.Contains(initial[0].Content, "root rules") {
		t.Fatalf("initial = %#v, want root AGENTS.md", initial)
	}

	scoped, err := p.LoadInstructions(context.Background(), core.InstructionLoadRequest{
		Existing: initial,
		ToolName: "read_file",
		ToolArgs: []byte(`{"path":"pkg/main.go"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(scoped) != 1 || scoped[0].Path != "pkg/AGENTS.md" || !strings.Contains(scoped[0].Content, "pkg rules") {
		t.Fatalf("scoped = %#v, want newly discovered pkg/AGENTS.md", scoped)
	}
}
