package tools_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/afterlune/lune"
	"github.com/afterlune/lune/app/access"
	"github.com/afterlune/lune/app/tools"
)

func TestKnownDenialIsNotUnknown(t *testing.T) {
	ctx := t.Context()
	workspace := t.TempDir()
	out := filepath.Join(t.TempDir(), "file")
	set, defs, e := tools.Default(tools.ToolsetOptions{Workspace: workspace, StateDir: t.TempDir()})
	if e != nil {
		t.Fatal(e)
	}
	defer set.Close(context.Background())
	msg, _ := json.Marshal(map[string]string{"path": out, "content": "fixture"})
	model := lune.ModelFunc(func(ctx context.Context, r lune.Request) (lune.Turn, error) {
		if len(r.Context) == 1 {
			return lune.Turn{Calls: []lune.Call{{ID: "q1", Name: "write_file", Input: string(msg)}, {ID: "q2", Name: "write_file", Input: `{"path":"peer","content":"should not run"}`}}}, nil
		}
		if len(r.Context) < 3 || r.Context[1].Output.Display() != "Error: permission denied." || !strings.Contains(r.Context[2].Output.Display(), "Skipped") {
			t.Error("expected settled denial and skipped peer")
		}
		return lune.Turn{Text: "denied"}, nil
	})
	s, e := lune.NewSession(lune.Config{Model: model, Defaults: defs, Authorize: access.Workspace.Authorize})
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	for _, prompt := range []string{"mock", "follow up"} {
		res, e := s.Run(ctx, prompt)
		if e != nil || res.Status != lune.StatusCompleted || res.Answer != "denied" {
			t.Fatal(res.Status, e)
		}
	}
	for _, name := range []string{out, filepath.Join(workspace, "peer")} {
		if _, err := os.Stat(name); !os.IsNotExist(err) {
			t.Fatalf("unexpected write: %v", err)
		}
	}
}
