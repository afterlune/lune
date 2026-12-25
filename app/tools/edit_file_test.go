package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestEditFileToolRespectsCanceledContext(t *testing.T) {
	workspace := t.TempDir()
	file := filepath.Join(workspace, "existing.txt")
	if err := os.WriteFile(file, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	result := (EditFileTool{Workspace: workspace}).Run(ctx, []byte(`{"path":"existing.txt","edits":[{"old_text":"original","new_text":"changed"}]}`))
	if !errors.Is(result.Err, context.Canceled) {
		t.Fatalf("edit_file error = %v, want context.Canceled", result.Err)
	}
	contents, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if string(contents) != "original" {
		t.Fatalf("existing.txt = %q, want original", contents)
	}
}

func TestBatchFileEdits(t *testing.T) {
	for _, tc := range []struct{ name, src, edits, want string }{
		{"original order", "a b c", `[{"old_text":"b","new_text":"a"},{"old_text":"a","new_text":"b"}]`, "b a c"},
		{"mixed", "\ufeffa\r\nb\r\nc\nd", `[{"old_text":"a\nb","new_text":"A\nB"},{"old_text":"d","new_text":""}]`, "\ufeffA\r\nB\r\nc\n"},
		{"exact first", "a\r\nb\na\nb", `[{"old_text":"a\nb","new_text":"A\nB"}]`, "a\r\nb\nA\nB"},
		{"no cascade", "a", `[{"old_text":"a","new_text":"b"},{"old_text":"b","new_text":"c"}]`, ""},
		{"overlap", "abc", `[{"old_text":"ab","new_text":"x"},{"old_text":"bc","new_text":"y"}]`, ""},
		{"ambiguous", "aaa", `[{"old_text":"aa","new_text":"z"}]`, ""},
		{"missing replacement", "abc", `[{"old_text":"abc"}]`, ""},
		{"no change", "abc", `[{"old_text":"abc","new_text":"abc"}]`, ""},
		{"changes cancel out", "ab", `[{"old_text":"a","new_text":""},{"old_text":"b","new_text":"ab"}]`, ""},
		{"empty", "abc", `[]`, ""},
		{"no fuzzy", "a b", `[{"old_text":"a  b","new_text":"x"}]`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "f")
			if err := os.WriteFile(path, []byte(tc.src), 0600); err != nil {
				t.Fatal(err)
			}
			r := (EditFileTool{Workspace: dir}).Run(t.Context(), []byte(`{"path":"f","edits":`+tc.edits+`}`))
			if tc.want == "" {
				if r.Err == nil || r.Details != nil {
					t.Fatal("accepted invalid edit")
				}
				tc.want = tc.src
			} else if r.Err != nil || r.Details == nil || len(r.Details.Changes) != 1 {
				t.Fatalf("invalid result: %v", r.Err)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != tc.want {
				t.Fatalf("got %q, want %q: %v", got, tc.want, err)
			}
		})
	}
}
