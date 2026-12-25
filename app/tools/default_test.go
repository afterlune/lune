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
	if len(defaults) != 6 {
		t.Fatalf("got %d default tools, want 6", len(defaults))
	}
	names := map[string]bool{}
	for _, d := range defaults {
		names[d.Name] = true
	}
	for _, name := range []string{"read_file", "write_file", "edit_file", "command", "web_search", "web_fetch"} {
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
	refusal, err := denied.Run(t.Context(), "write")
	if err != nil || refusal.Status != lune.StatusCompleted || refusal.Final == nil {
		t.Fatalf("denial stalled session: %v, %v", refusal.Status, err)
	}
	history := refusal.Final.History
	if len(history) != 4 || history[1].Call.Name != "write_file" || !strings.Contains(history[1].Output.Display(), "permission denied") || history[2].Call.Name != "read_file" {
		t.Fatal("expected denied write followed by read")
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

func TestEmbeddedMediaBudget(t *testing.T) {
	dir := t.TempDir()
	const png = "\x89PNG\r\n\x1a\n"
	const mp3 = "\xff\xfb\x90\x64" + "0000000000000000"
	const mp4 = "\x00\x00\x00\x10ftypisom0000moovmdat"
	for _, tc := range []struct {
		data    string
		limit   int
		want    string
		enabled bool
	}{
		{png, 1024, "image input", false}, {png, 1024, "image/png", true}, {png, 45, "exceeds the tool output budget", true},
		{mp3, 1024, "audio input", false}, {mp3, 1024, "audio/mpeg", true}, {mp4, 1024, "video/mp4", true}, {mp4, 54, "exceeds the tool output budget", true},
	} {
		if err := os.WriteFile(filepath.Join(dir, "sample"), []byte(tc.data), 0600); err != nil {
			t.Fatal(err)
		}
		set, defaults, err := tools.Default(tools.ToolsetOptions{Workspace: dir, StateDir: t.TempDir(), SupportsInputImages: tc.enabled, SupportsInputAudio: tc.enabled, SupportsInputVideo: tc.enabled})
		if err != nil {
			t.Fatal(err)
		}
		defer set.Close(context.Background())
		s, err := lune.NewSession(lune.Config{Defaults: defaults, Authorize: access.ReadOnly.Authorize, Limits: lune.Limits{MaxOutputBytes: tc.limit}, Model: lune.ModelFunc(func(ctx context.Context, r lune.Request) (lune.Turn, error) {
			if len(r.Context) == 1 {
				return lune.Turn{Calls: []lune.Call{{ID: "media", Name: "read_file", Input: `{"path":"sample"}`}}}, nil
			}
			return lune.Turn{Text: r.Context[1].Output.Display()}, nil
		})})
		if err != nil {
			t.Fatal(err)
		}
		result, err := s.Run(t.Context(), "read")
		if err != nil || !strings.Contains(result.Answer, tc.want) {
			t.Fatalf("want %q, got %q, %v", tc.want, result.Answer, err)
		}
	}
}

func TestDefaultFileReceipts(t *testing.T) {
	for _, mode := range []string{"full", "create", "same-batch", "clipped", "partial", "edit-only", "read-edit", "external", "delete", "next-task", "restart", "fork"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			path := filepath.Join(dir, "file")
			put := func(content string) {
				if err := os.WriteFile(path, []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if mode != "create" {
				put("first\nsecond")
			}
			set, defaults, err := tools.Default(tools.ToolsetOptions{Workspace: dir, StateDir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			defer set.Close(context.Background())
			read := lune.Call{ID: "r", Name: "read_file", Input: `{"path":"file"}`}
			edit := lune.Call{ID: "e", Name: "edit_file", Input: `{"path":"file","edits":[{"old_text":"first","new_text":"edited"}]}`}
			write := lune.Call{ID: "w", Name: "write_file", Input: `{"path":"file","content":"new"}`}
			batches := [][]lune.Call{{read}, {write}}
			want := "first\nsecond"
			cfg := lune.Config{Store: &lune.Memory{}, Defaults: defaults, Authorize: access.Workspace.Authorize}
			switch mode {
			case "full", "restart":
				want = "new"
			case "create":
				batches[0] = []lune.Call{{ID: "c", Name: "write_file", Input: `{"path":"file","content":"initial"}`}}
				want = "new"
			case "clipped":
				cfg.Limits.MaxOutputBytes = 4
			case "partial":
				batches[0][0].Input = `{"path":"file","limit":1}`
			case "same-batch":
				batches = [][]lune.Call{{read, write}}
			case "edit-only":
				batches[0] = []lune.Call{edit}
				want = "edited\nsecond"
			case "read-edit":
				batches = [][]lune.Call{{read}, {edit}, {write}}
				want = "new"
			case "external":
				want = "user\nsecond"
			}
			step := 0
			interrupted := false
			cfg.Model = lune.ModelFunc(func(_ context.Context, req lune.Request) (lune.Turn, error) {
				if step == 1 {
					switch mode {
					case "external":
						put(want)
					case "delete":
						if err := os.Remove(path); err != nil {
							t.Fatal(err)
						}
					case "restart", "fork", "next-task":
						if !interrupted {
							interrupted = true
							if mode != "restart" {
								return lune.Turn{Text: "done"}, nil
							}
							return lune.Turn{}, os.ErrDeadlineExceeded
						}
					}
				}
				if step == len(batches) {
					return lune.Turn{Text: "done"}, nil
				}
				calls := batches[step]
				step++
				return lune.Turn{Calls: calls}, nil
			})
			s, err := lune.NewSession(cfg)
			if err != nil {
				t.Fatal(err)
			}
			r, err := s.Run(ctx, "test")
			if mode == "restart" {
				if err == nil {
					t.Fatal("missing simulated interruption")
				}
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				s, err = lune.OpenSession(ctx, s.ID(), cfg)
				if err != nil {
					t.Fatal(err)
				}
				e, err2 := s.Resume(ctx)
				if err2 != nil {
					t.Fatal(err2)
				}
				r, err = e.Wait(ctx)
			} else if (mode == "next-task" || mode == "fork") && err == nil {
				if mode == "fork" {
					s, err = s.Fork(ctx)
					if err != nil {
						t.Fatal(err)
					}
				}
				r, err = s.Run(ctx, "next")
			}
			if err != nil || r.Status != lune.StatusCompleted || r.Final == nil {
				t.Fatalf("run %s: %v", r.Status, err)
			}
			if len(r.Final.Private.Values) != 0 || len(r.Final.Private.Pending) != 0 {
				t.Error("terminal state retained private data")
			}
			got, err := os.ReadFile(path)
			if mode == "delete" {
				if !os.IsNotExist(err) {
					t.Fatal("recreated removed file")
				}
				return
			}
			if err != nil || string(got) != want {
				t.Errorf("got %q want %q, %v", got, want, err)
			}
		})
	}
}
