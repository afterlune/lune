package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/afterlune/lune"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/taskdiff"
)

func TestFileChangeCountsSeparateEditsAndFinalNewline(t *testing.T) {
	for _, tc := range []struct {
		before, after  string
		added, removed int
	}{
		{"", "hello\n", 1, 0},
		{"one\ntwo\nthree\nfour\nfive\n", "ONE\ntwo\nthree\nfour\nFIVE\n", 2, 2},
		{"one", "one\n", 1, 1},
	} {
		change := fileChange("file", tc.before, tc.after).Changes[0]
		if change.Added != tc.added || change.Removed != tc.removed {
			t.Fatalf("change=%+v", change)
		}
	}
}

func afterRead(t testing.TB, dir, path string) context.Context {
	t.Helper()
	args, err := json.Marshal(map[string]string{"path": path})
	if err != nil {
		t.Fatal(err)
	}
	r := (ReadFileTool{Workspace: dir}).Run(t.Context(), args)
	if r.Err != nil || r.Private.Key == "" {
		t.Fatalf("missing read receipt: %v", r.Err)
	}
	var s lune.PrivateState
	s.Record("read", r.Private)
	s.Delivered("read", r.Output)
	return s.Context(t.Context())
}

func TestEditAndWriteReturnActualChangesOnlyAfterSuccess(t *testing.T) {
	workspace := t.TempDir()
	path := filepath.Join(workspace, "file.txt")
	if err := os.WriteFile(path, []byte("first\nsecond\n"), 0600); err != nil {
		t.Fatal(err)
	}
	beforeInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	result := (EditFileTool{Workspace: workspace}).Run(context.Background(), json.RawMessage(`{"path":"file.txt","edits":[{"old_text":"second","new_text":"changed"}]}`))
	if result.Err != nil || result.Details == nil || result.Details.Changes[0].Added != 1 || result.Details.Changes[0].Removed != 1 {
		t.Fatalf("edit=%+v", result)
	}
	result = (EditFileTool{Workspace: workspace}).Run(context.Background(), json.RawMessage(`{"path":"file.txt","edits":[{"old_text":"missing","new_text":"changed"}]}`))
	if result.Err == nil || result.Details != nil {
		t.Fatal("failed edit reported changes")
	}
	result = (WriteFileTool{Workspace: workspace}).Run(afterRead(t, workspace, "file.txt"), json.RawMessage(`{"path":"file.txt","content":"new\n"}`))
	if result.Err != nil || result.Details == nil || result.Details.Changes[0].Removed != 2 {
		t.Fatalf("write=%+v", result)
	}
	afterInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if beforeInfo.Mode().Perm() != afterInfo.Mode().Perm() {
		t.Fatalf("replacement changed file permissions from %v to %v", beforeInfo.Mode().Perm(), afterInfo.Mode().Perm())
	}
}

func TestDiffPreviewIsBounded(t *testing.T) {
	change := fileChange("file", "", strings.Repeat("a\n", 1000)).Changes[0]
	if !change.Truncated || len(change.Lines) > 512 || change.Added != 1000 {
		t.Fatalf("change counts=%d lines=%d truncated=%v", change.Added, len(change.Lines), change.Truncated)
	}
}

func TestLargeUnobservedOverwriteRejected(t *testing.T) {
	workspace := t.TempDir()
	path := filepath.Join(workspace, "large.txt")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", maxDiffSourceBytes+1)), 0600); err != nil {
		t.Fatal(err)
	}
	result := (WriteFileTool{Workspace: workspace}).Run(context.Background(), json.RawMessage(`{"path":"large.txt","content":"new"}`))
	if result.Err == nil || result.Details != nil {
		t.Fatalf("large-file write=%+v", result)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != strings.Repeat("x", maxDiffSourceBytes+1) {
		t.Fatal("large file was overwritten")
	}
}

func TestConfirmedWorkspaceWrites(t *testing.T) {
	dir := t.TempDir()
	ctx := publictool.WithInvocationID(t.Context(), "inv")
	ctx, w := taskdiff.Capture(ctx, "inv")
	result := (WriteFileTool{Workspace: dir}).Run(ctx, []byte(`{"path":"f","content":"new"}`))
	if result.Err != nil || w.Path != "f" || w.BeforeHash != "" || w.After != "new" || w.AfterHash == "" {
		t.Fatalf("create %v %+v", result.Err, w)
	}
	ctx, next := taskdiff.Capture(ctx, "inv")
	edit := EditFileTool{Workspace: dir}
	args := []byte(`{"path":"f","edits":[{"old_text":"new","new_text":"final"}]}`)
	if r := edit.Run(ctx, args); r.Err != nil || next.BeforeVersion != w.AfterVersion || next.BeforeHash != w.AfterHash || next.After != "final" {
		t.Fatalf("edit %v %+v", r.Err, next)
	}
	ctx, failed := taskdiff.Capture(ctx, "inv")
	if r := edit.Run(ctx, args); r.Err == nil || failed.Path != "" {
		t.Fatal("reported failed write")
	}
}
