package tools_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/afterlune/lune"
	"github.com/afterlune/lune/app/access"
	"github.com/afterlune/lune/app/tools"
)

func TestDefaultSessionTools(t *testing.T) {
	workspace := t.TempDir()
	set, defaults, err := tools.Default(tools.ToolsetOptions{Workspace: workspace, StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer set.Close(context.Background())
	names := map[string]bool{}
	for _, d := range defaults {
		names[d.Name] = true
	}
	for _, name := range []string{"read_file", "write_file", "edit_file", "command", "web_search", "web_fetch", "glob", "grep", "list_dir", "read_image"} {
		if !names[name] {
			t.Errorf("missing %q", name)
		}
	}
	model := lune.ModelFunc(func(ctx context.Context, req lune.Request) (lune.Turn, error) {
		if len(req.Context) == 1 {
			return lune.Turn{Calls: []lune.Call{
				{ID: "1", Name: "write_file", Input: `{"path":"sample","content":"example"}`},
				{ID: "2", Name: "read_file", Input: `{"path":"sample","start_line":null,"limit":null}`},
			}}, nil
		}
		return lune.Turn{Text: req.Context[2].Output.Display()}, nil
	})
	cfg := lune.Config{Model: model, Defaults: defaults, Authorize: access.ReadOnly.Authorize}
	denied, err := lune.NewSession(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := denied.Run(t.Context(), "write"); err == nil {
		t.Fatal("write allowed in read-only mode")
	}
	if _, err := os.Stat(filepath.Join(workspace, "sample")); !os.IsNotExist(err) {
		t.Fatalf("unexpected file: %v", err)
	}
	cfg.Authorize = access.Workspace.Authorize
	s, err := lune.NewSession(cfg)
	if err != nil {
		t.Fatal(err)
	}
	result, err := s.Run(t.Context(), "write and read")
	if err != nil || !strings.Contains(result.Answer, "example") {
		t.Fatalf("%+v %v", result, err)
	}
}
