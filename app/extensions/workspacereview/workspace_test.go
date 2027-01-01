package workspacereview

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func desktopFixture(t *testing.T) *Workspace {
	t.Helper()
	root := t.TempDir()
	info, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	return NewWorkspace(root, t.TempDir(), info)
}
func TestDesktopReviewedDocument(t *testing.T) {
	w := desktopFixture(t)
	path := filepath.Join(w.dir, "测试.txt")
	write := func(value string) {
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("\ufeffone\r\ntwo")
	doc, err := w.Read("测试.txt")
	if err != nil || !doc.BOM {
		t.Fatal(doc, err)
	}
	doc.Text = "user\r\ntext"
	saved, err := w.Save(t.Context(), "测试.txt", doc)
	if err != nil || saved.Version == doc.Version {
		t.Fatal(saved, err)
	}
	if b, _ := os.ReadFile(path); string(b) != "\ufeffuser\r\ntext" {
		t.Fatal(string(b))
	}
	write("new content")
	latest, err := w.Save(t.Context(), "测试.txt", saved)
	if !errors.Is(err, ErrChanged) || latest.Text != "new content" {
		t.Fatal(latest, err)
	}
	for _, p := range []string{".git/config", ".lune/state", "../outside", "nested/.git/config"} {
		if _, err = w.Read(p); !errors.Is(err, os.ErrPermission) && !errors.Is(err, os.ErrInvalid) {
			t.Errorf("%q: %v", p, err)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Save(t.Context(), "测试.txt", saved); err == nil {
		t.Fatal("recreated missing file")
	}
}
func TestDesktopGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("Git unavailable")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "Fixture")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@example.invalid")
	t.Setenv("GIT_COMMITTER_NAME", "Fixture")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@example.invalid")
	w := desktopFixture(t)
	ctx := context.Background()
	if _, err := w.git(ctx, nil, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		if _, err := w.git(ctx, nil, args...); err != nil {
			t.Fatal(err)
		}
	}
	status := func() Repository {
		t.Helper()
		s, e := w.Status(ctx)
		if e != nil {
			t.Fatal(e)
		}
		return s
	}
	path := "测试 [1].txt"
	write := func(text string) {
		if err := os.WriteFile(filepath.Join(w.dir, path), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	toggle := func(s Repository, i int) {
		t.Helper()
		p, err := w.Diff(ctx, s.Changes[i])
		if err != nil {
			t.Fatal(err)
		}
		if err = w.ToggleStage(ctx, s, p); err != nil {
			t.Fatal(err)
		}
	}
	write("one\n")
	s := status()
	if len(s.Changes) != 1 || s.Changes[0].Path != path || s.Head != "(initial)" {
		t.Fatal(s)
	}
	toggle(s, 0)
	toggle(status(), 0)
	toggle(status(), 0)
	if err := w.CommitStaged(ctx, status(), "fixture"); err != nil {
		t.Fatal(err)
	}
	write("two\n")
	toggle(status(), 0)
	write("three\n")
	s = status()
	if len(s.Changes) != 2 || !s.Changes[0].Staged || s.Changes[1].Staged {
		t.Fatal(s)
	}
	p, err := w.Diff(ctx, s.Changes[0])
	if err != nil || !strings.Contains(p.Patch, "+two") {
		t.Fatal(p, err)
	}
	unstaged, err := w.Diff(ctx, s.Changes[1])
	if err != nil || !strings.Contains(unstaged.Patch, "+three") {
		t.Fatal(unstaged, err)
	}
	write("four\n")
	if err := w.ToggleStage(ctx, s, unstaged); !errors.Is(err, errRefresh) {
		t.Fatal("accepted stale diff", err)
	}
	git("add", "--", path)
	if err := w.CommitStaged(ctx, s, "stale"); !errors.Is(err, errRefresh) {
		t.Fatal("accepted stale index", err)
	}
	toggle(status(), 0)
	if data, _ := os.ReadFile(filepath.Join(w.dir, path)); string(data) != "four\n" {
		t.Fatal("unstage modified working copy")
	}
	git("add", "--", path)
	if err := w.CommitStaged(ctx, status(), "second"); err != nil {
		t.Fatal(err)
	}
	git("mv", "--", path, "after.txt")
	s = status()
	if len(s.Changes) != 1 || s.Changes[0].From != path || s.Changes[0].Status != "R" {
		t.Fatal(s)
	}
	toggle(s, 0)
	if len(status().Changes) != 2 {
		t.Fatal("expected deletion and untracked file")
	}
	commits, err := w.History(ctx)
	if err != nil || len(commits) != 2 {
		t.Fatal(commits, err)
	}
	if diff, err := w.CommitDiff(ctx, commits[0].ID); err != nil || !strings.Contains(diff, "+four") {
		t.Fatal(diff, err)
	}
}
func TestDesktopGitConflictedPaths(t *testing.T) {
	r, err := parseStatus([]byte("# branch.oid abc\x00# branch.head main\x00# branch.ab +2 -4\x00u UU N... 1 2 3 4 a b c file with spaces\x00"))
	if err != nil || len(r.Changes) != 1 || !r.Changes[0].Conflict || r.Changes[0].Path != "file with spaces" || r.Ahead != 2 || r.Behind != 4 {
		t.Fatal(r, err)
	}
}

func TestDesktopGitUntrackedBinaryAndLiteralPaths(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("Git unavailable")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	w := desktopFixture(t)
	ctx := t.Context()
	if _, err := w.git(ctx, nil, "init", "-q"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"-x[1].bin", "-x1.bin"} {
		if err := os.WriteFile(filepath.Join(w.dir, p), []byte{0, 1, 2}, 0600); err != nil {
			t.Fatal(err)
		}
	}
	r, err := w.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range r.Changes {
		if c.Path != "-x[1].bin" {
			continue
		}
		preview, err := w.Diff(ctx, c)
		if err != nil || !preview.Binary {
			t.Fatal("expected omitted binary", err)
		}
		if err := w.ToggleStage(ctx, r, preview); err != nil {
			t.Fatal(err)
		}
	}
	out, err := w.git(ctx, nil, "ls-files", "-z")
	if err != nil || string(out) != "-x[1].bin\x00" {
		t.Fatal("unexpected staged file", err)
	}
}

func TestGitStageBindsWorkspaceAndSerializesWriters(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("Git unavailable")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	ctx := t.Context()
	fixture := func() (*Workspace, Repository, Preview) {
		w := desktopFixture(t)
		if _, err := w.git(ctx, nil, "init", "-b", "main"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(w.dir, "a.txt"), []byte("review me"), 0600); err != nil {
			t.Fatal(err)
		}
		repo, err := w.Status(ctx)
		if err != nil || len(repo.Changes) != 1 {
			t.Fatal(err)
		}
		preview, err := w.Diff(ctx, repo.Changes[0])
		if err != nil {
			t.Fatal(err)
		}
		return w, repo, preview
	}
	first, reviewed, preview := fixture()
	second, _, other := fixture()
	if err := second.ToggleStage(ctx, reviewed, other); !errors.Is(err, errRefresh) {
		t.Error("used decision from another repository", err)
	}
	another := NewWorkspace(first.dir, first.state, first.identity)
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, host := range []*Workspace{first, another} {
		wg.Go(func() { errs <- host.ToggleStage(ctx, reviewed, preview) })
	}
	wg.Wait()
	close(errs)
	applied := 0
	for err := range errs {
		switch {
		case err == nil:
			applied++
		case !errors.Is(err, errRefresh):
			t.Error("competing write did not request a new review", err)
		}
	}
	if applied != 1 {
		t.Fatalf("applied %d competing decisions", applied)
	}
}
