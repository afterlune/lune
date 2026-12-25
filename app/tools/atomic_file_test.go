package tools

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestReplaceFileLeavesOriginalWhenStagingFails(t *testing.T) {
	workspace := t.TempDir()
	path := filepath.Join(workspace, "existing.txt")
	if err := os.WriteFile(path, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	wantErr := errors.New("injected write failure")
	m, err := beginMutation(t.Context(), root, "existing.txt", path, "", partialEdit)
	if err != nil {
		t.Fatal(err)
	}
	defer m.close()
	err = m.replace(t.Context(), func(destination io.Writer) error {
		if _, err := io.WriteString(destination, "partial"); err != nil {
			return err
		}
		return wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("replaceFile error = %v, want injected error", err)
	}
	contents, err := os.ReadFile(path)
	if err != nil || string(contents) != "original" {
		t.Fatalf("existing file = %q, error = %v; want original contents", contents, err)
	}
	entries, err := os.ReadDir(workspace)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "existing.txt" {
		t.Fatalf("staging files were not cleaned up: %#v", entries)
	}
}

func TestEditLargeFileMatchesAcrossReadChunks(t *testing.T) {
	workspace := t.TempDir()
	filePath := filepath.Join(workspace, "large.txt")
	needle := "cross-chunk-needle"
	content := make([]byte, maxDiffSourceBytes+64*1024)
	for index := range content {
		content[index] = 'a'
	}
	matchAt := 64*1024 - 5
	copy(content[matchAt:], needle)
	if err := os.WriteFile(filePath, content, 0o600); err != nil {
		t.Fatal(err)
	}
	args := `{"path":"large.txt","edits":[{"old_text":"` + needle + `","new_text":"replacement"}]}`
	result := (EditFileTool{Workspace: workspace}).Run(context.Background(), []byte(args))
	if result.Err != nil || result.Output != "Updated large.txt" || result.Details != nil {
		t.Fatalf("large edit = %#v", result)
	}
	updated, err := os.ReadFile(filePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(updated[matchAt:matchAt+len("replacement")]) != "replacement" {
		t.Fatalf("replacement at chunk boundary = %q", updated[matchAt:matchAt+len("replacement")])
	}
	if len(updated) != len(content)-len(needle)+len("replacement") {
		t.Fatalf("updated file length = %d, want %d", len(updated), len(content)-len(needle)+len("replacement"))
	}
}

func TestLargeEditWithNonUniqueTextLeavesOriginal(t *testing.T) {
	workspace := t.TempDir()
	filePath := filepath.Join(workspace, "large.txt")
	content := make([]byte, maxDiffSourceBytes+10)
	for index := range content {
		content[index] = 'a'
	}
	copy(content[100:], "needle")
	copy(content[200:], "needle")
	if err := os.WriteFile(filePath, content, 0o600); err != nil {
		t.Fatal(err)
	}
	result := (EditFileTool{Workspace: workspace}).Run(context.Background(), []byte(`{"path":"large.txt","edits":[{"old_text":"needle","new_text":"changed"}]}`))
	if result.Err == nil {
		t.Fatal("edit with multiple matches succeeded")
	}
	updated, err := os.ReadFile(filePath)
	if err != nil || string(updated) != string(content) {
		t.Fatalf("file changed after rejected edit; error = %v", err)
	}
}

func TestConditionalFilePublish(t *testing.T) {
	for _, kind := range []string{"create", "replace", "rewrite", "delete", "cancel"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			dir := t.TempDir()
			path := filepath.Join(dir, "file")
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			write := func(s string) {
				if err := os.WriteFile(path, []byte(s), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if kind != "create" {
				write("first")
			}
			m, err := beginMutation(ctx, root, "file", path, t.TempDir(), partialEdit)
			if err != nil {
				t.Fatal(err)
			}
			m.close()
			want := "saved"
			err = m.replace(ctx, func(w io.Writer) error {
				switch kind {
				case "cancel":
					cancel()
					want = "first"
				case "delete":
					return os.Remove(path)
				case "replace":
					if err := os.Rename(path, path+".old"); err != nil {
						return err
					}
					want = "first"
					write(want)
				default:
					write(want)
				}
				_, err := io.WriteString(w, "lune")
				return err
			})
			if !errors.Is(err, errFileConflict) && !errors.Is(err, context.Canceled) {
				t.Fatalf("publish: %v", err)
			}
			got, err := os.ReadFile(path)
			if kind == "delete" {
				if !os.IsNotExist(err) {
					t.Fatal("restored deleted file")
				}
			} else if err != nil || string(got) != want {
				t.Fatalf("external change lost %q %v", got, err)
			}
			if files, _ := filepath.Glob(filepath.Join(dir, ".lune-tmp-*")); len(files) != 0 {
				t.Fatal("staging file leaked")
			}
		})
	}
}

func TestStaleFileApproval(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file")
	tool := EditFileTool{Workspace: dir}
	args := []byte(`{"path":"file","edits":[{"old_text":"old","new_text":"changed"}]}`)
	if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	first, err := tool.PrepareAuthorization(t.Context(), args, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("old plus user work"), 0600); err != nil {
		t.Fatal(err)
	}
	second, err := tool.PrepareAuthorization(t.Context(), args, "", false)
	if err != nil || second.ExtraFingerprint == first.ExtraFingerprint {
		t.Fatal("stale approval", err)
	}
	ctx, err := tool.FinalizeAuthorization(t.Context(), args, first)
	if err != nil {
		t.Fatal(err)
	}
	if result := tool.Run(ctx, args); !errors.Is(result.Err, errFileConflict) {
		t.Fatal("approval applied to changed file", result.Err)
	}
}

func TestConcurrentFilePublish(t *testing.T) {
	dir, state := t.TempDir(), t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	path := filepath.Join(dir, "x")
	for _, candidates := range [][]string{{"one", "two"}, {"three", "four"}} {
		ready, done := make(chan struct{}, 2), make(chan error, 2)
		start := make(chan struct{})
		for _, content := range candidates {
			m, err := beginMutation(t.Context(), root, "x", path, state, partialEdit)
			if err != nil {
				t.Fatal(err)
			}
			m.close()
			go func() {
				done <- m.replace(t.Context(), func(w io.Writer) error {
					ready <- struct{}{}
					<-start
					_, err := io.WriteString(w, content)
					return err
				})
			}()
		}
		<-ready
		<-ready
		close(start)
		a, b := <-done, <-done
		if (a == nil) == (b == nil) || !errors.Is(errors.Join(a, b), errFileConflict) {
			t.Fatalf("want one conflict: %v %v", a, b)
		}
	}
}
