package app

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	core "github.com/afterlune/lune/core"
	codingworkspace "github.com/afterlune/lune/ext/coding/workspace"
	"github.com/afterlune/lune/internal/resume"
	"github.com/afterlune/lune/internal/settings"
)

func TestResumeCommand(t *testing.T) {
	flags, err := ParseFlags([]string{"resume", "--all", "abcd"})
	if err != nil || !flags.Resume || !flags.ResumeAll || flags.SessionID != "abcd" || flags.Prompt != "" {
		t.Fatal(flags, err)
	}
	for _, arg := range []string{"--", "--prompt"} {
		f, err := ParseFlags([]string{arg, "resume"})
		if err != nil || f.Resume || f.Prompt != "resume" {
			t.Fatal(f, err)
		}
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg-config"))
	t.Setenv("APPDATA", filepath.Join(home, "appdata"))
	dir := t.TempDir()
	var out strings.Builder
	if err := RunWithStreams([]string{"resume", "-C", dir}, nil, &out, &out); err != nil || !strings.Contains(out.String(), "No saved sessions") {
		t.Fatal(out.String(), err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".lune")); !os.IsNotExist(err) {
		t.Fatal("created a workspace .lune while browsing", err)
	}
	stateDir, err := codingworkspace.StateDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stateDir); !os.IsNotExist(err) {
		t.Fatal("created a state dir while browsing", err)
	}
}

func TestResumeRebindFlag(t *testing.T) {
	flags, err := ParseFlags([]string{"resume", "--rebind", "session-id", "-C", "/tmp/work"})
	if err != nil || !flags.Resume || !flags.Rebind || flags.SessionID != "session-id" {
		t.Fatalf("flags=%+v err=%v", flags, err)
	}
	if _, err := ParseFlags([]string{"resume", "--rebind"}); err == nil {
		t.Fatal("Parsing --rebind without a session ID succeeded")
	}
}

func TestResumeWorkspaceHandoff(t *testing.T) {
	writeUserProjectConfigForTest(t, `{"models":{"providers":{"host":{"protocol":"responses","baseURL":"http://127.0.0.1:1","apiKey":"test"}},"profiles":{"primary":{"provider":"host","model":"test"}},"defaultProfile":"primary"},"runtime":{}}`)
	ctx := context.Background()
	src, dst := t.TempDir(), t.TempDir()
	client, err := newCore(dst)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := client.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.SetSessionPermissionMode(ctx, saved.ID, "read-only"); err != nil {
		t.Fatal(err)
	}
	if err := client.Close(ctx); err != nil {
		t.Fatal(err)
	}
	for _, startup := range []bool{false, true} {
		input, err := os.CreateTemp(t.TempDir(), "input")
		if err != nil {
			t.Fatal(err)
		}
		defer input.Close()
		args := []string{"--cli", "-C", src}
		title := "cross-directory"
		if startup {
			args = []string{"resume", "--cli", "-C", src, "--all", saved.ID[:10]}
			title = "startup"
		} else {
			input.WriteString("/resume --all\n/resume --all " + saved.ID[:10] + "\n")
		}
		input.WriteString("/title " + title + "\n/exit\n")
		input.Seek(0, 0)
		var out, diag strings.Builder
		if err := RunWithStreams(args, input, &out, &diag); err != nil {
			t.Fatal(err, out.String(), diag.String())
		}
		if !strings.Contains(out.String(), "Title · ") {
			t.Fatalf("lost buffered input: %s %s", out.String(), diag.String())
		}
	}
	client, err = newCore(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close(ctx)
	got, err := client.GetSession(ctx, saved.ID)
	if err != nil || got.Title != "startup" || got.Workspace != dst || got.Settings.PermissionMode != "read-only" {
		t.Fatal(got, err)
	}
	client, err = newCore(src)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close(ctx)
	if entries, err := client.ListSessionIndex(ctx, true); err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
	for _, ws := range []string{src, dst} {
		if _, err := os.Stat(filepath.Join(ws, ".lune")); !os.IsNotExist(err) {
			t.Fatalf("unexpected .lune directory created in workspace %s: %v", ws, err)
		}
	}
}

func TestResumeFailedHandoffRestoresCurrentSession(t *testing.T) {
	writeUserProjectConfigForTest(t, `{"models":{"providers":{"host":{"protocol":"responses","baseURL":"http://127.0.0.1:1","apiKey":"test"}},"profiles":{"primary":{"provider":"host","model":"test"}},"defaultProfile":"primary"},"runtime":{}}`)
	ctx := context.Background()
	create := func(dir string) string {
		client, err := newCore(dir)
		if err != nil {
			t.Fatal(err)
		}
		saved, err := client.CreateSession(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := client.Close(ctx); err != nil {
			t.Fatal(err)
		}
		return saved.ID
	}
	src, dst := t.TempDir(), t.TempDir()
	original, target := create(src), create(dst)
	// The index can be read, but the runtime must refuse this newer schema.
	dstStateDir, err := codingworkspace.StateDir(dst)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dstStateDir, "lune.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA user_version=99999"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	input, err := os.CreateTemp(t.TempDir(), "input")
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	if _, err := input.WriteString("/resume --all " + target + "\n/title\n/exit\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := input.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	var out, diag strings.Builder
	err = RunWithStreams([]string{"resume", "-C", src, "--cli", original}, input, &out, &diag)
	if err != nil || !strings.Contains(diag.String(), "Restoring previous workspace") || !strings.Contains(out.String(), original) {
		t.Fatalf("failed handoff: %v; %s %s", err, out.String(), diag.String())
	}
}

func TestSymlinkWorkspaceSharesSessionsWithRealPath(t *testing.T) {
	writeUserProjectConfigForTest(t, `{"models":{"providers":{"host":{"protocol":"responses","baseURL":"http://127.0.0.1:1","apiKey":"test"}},"profiles":{"primary":{"provider":"host","model":"test"}},"defaultProfile":"primary"},"runtime":{}}`)
	ctx := context.Background()

	realDir := filepath.Join(t.TempDir(), "project")
	if err := os.MkdirAll(realDir, 0700); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(t.TempDir(), "project-link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	canonicalReal, err := codingworkspace.CanonicalPath(realDir)
	if err != nil {
		t.Fatal(err)
	}

	// Open via symlink and create a session.
	client, err := newCore(linkDir)
	if err != nil {
		t.Fatal(err)
	}
	if client.Workspace() != canonicalReal {
		_ = client.Close(ctx)
		t.Fatalf("client.Workspace() = %q, want canonical %q", client.Workspace(), canonicalReal)
	}
	saved, err := client.CreateSession(ctx, nil)
	if err != nil {
		_ = client.Close(ctx)
		t.Fatal(err)
	}
	if saved.Workspace != canonicalReal {
		_ = client.Close(ctx)
		t.Fatalf("saved.Workspace = %q, want canonical %q", saved.Workspace, canonicalReal)
	}
	if err := client.Close(ctx); err != nil {
		t.Fatal(err)
	}

	// Delete settings.db completely to prove cross-workspace discovery does not depend on it.
	settingsPath, err := settings.UserSettingsPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(settingsPath); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}

	// Reopen via the real path: both GetSession and ListSessionIndex must find the session.
	reopened, err := newCore(realDir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close(ctx)
	got, err := reopened.GetSession(ctx, saved.ID)
	if err != nil || got.Workspace != canonicalReal {
		t.Fatalf("reopened.GetSession = %+v, err=%v", got, err)
	}
	entries, err := reopened.ListSessionIndex(ctx, false)
	if err != nil || len(entries) != 1 || entries[0].ID != saved.ID {
		t.Fatalf("reopened.ListSessionIndex = %+v, err=%v", entries, err)
	}

	// resume --all from an unrelated workspace must still find the session without settings.db.
	items, skipped, err := resume.List(ctx, t.TempDir(), true)
	if err != nil || skipped != 0 || len(items) != 1 || items[0].ID != saved.ID || items[0].Workspace != canonicalReal {
		t.Fatalf("resume.List(all) = %+v skipped=%d err=%v", items, skipped, err)
	}
}

func TestRecreatedWorkspaceKeepsOldSessionInspectableUntilRebound(t *testing.T) {
	writeUserProjectConfigForTest(t, `{"models":{"providers":{"host":{"protocol":"responses","baseURL":"http://127.0.0.1:1","apiKey":"test"}},"profiles":{"primary":{"provider":"host","model":"test"}},"defaultProfile":"primary"},"runtime":{}}`)
	ctx := context.Background()
	parent := t.TempDir()
	ws := filepath.Join(parent, "repo")
	if err := os.MkdirAll(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	first, err := newCore(ws)
	if err != nil {
		t.Fatal(err)
	}
	oldSess, err := first.CreateSession(ctx, nil)
	if err != nil {
		_ = first.Close(ctx)
		t.Fatal(err)
	}
	if oldSess.WorkspaceIdentity == "" {
		_ = first.Close(ctx)
		t.Fatal("expected WorkspaceIdentity on created session")
	}
	if err := first.Close(ctx); err != nil {
		t.Fatal(err)
	}

	// Keep old directory alive so the OS cannot immediately reuse its inode.
	if err := os.Rename(ws, filepath.Join(parent, "repo-old")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	recreated, err := newCore(ws)
	if err != nil {
		t.Fatal(err)
	}
	defer recreated.Close(ctx)

	// Same SQLite database is used, so the old session remains inspectable but cannot run until rebound.
	if staleRuntime, err := recreated.OpenSessionRuntime(ctx, oldSess.ID); err != nil {
		t.Fatalf("OpenSessionRuntime on recreated workspace = %v, want inspection access", err)
	} else {
		_ = staleRuntime.Close(ctx)
	}
	input, err := core.NewTaskInput("must not run before rebind")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := recreated.RunTask(ctx, core.TaskRequest{SessionID: oldSess.ID, Input: input}); !errors.Is(err, core.ErrWorkspaceIdentityMismatch) {
		t.Fatalf("RunTask on recreated workspace = %v, want ErrWorkspaceIdentityMismatch", err)
	}
	newSess, err := recreated.CreateSession(ctx, nil)
	if err != nil {
		t.Fatalf("CreateSession on recreated workspace: %v", err)
	}
	if newSess.WorkspaceIdentity == "" || newSess.WorkspaceIdentity == oldSess.WorkspaceIdentity {
		t.Fatalf("expected distinct identity: old=%q new=%q", oldSess.WorkspaceIdentity, newSess.WorkspaceIdentity)
	}
	rebound, err := recreated.RebindSession(ctx, oldSess.ID)
	if err != nil {
		t.Fatalf("RebindSession: %v", err)
	}
	if rebound.WorkspaceIdentity != newSess.WorkspaceIdentity {
		t.Fatalf("rebound.WorkspaceIdentity = %q, want %q", rebound.WorkspaceIdentity, newSess.WorkspaceIdentity)
	}
	if rt, err := recreated.OpenSessionRuntime(ctx, oldSess.ID); err != nil {
		t.Fatalf("OpenSessionRuntime after rebind: %v", err)
	} else {
		_ = rt.Close(ctx)
	}
}

func TestResumeRebindCommandRecoversRecreatedWorkspace(t *testing.T) {
	writeUserProjectConfigForTest(t, `{"models":{"providers":{"host":{"protocol":"responses","baseURL":"http://127.0.0.1:1","apiKey":"test"}},"profiles":{"primary":{"provider":"host","model":"test"}},"defaultProfile":"primary"},"runtime":{}}`)
	ctx := context.Background()
	parent := t.TempDir()
	workspace := filepath.Join(parent, "repo")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	first, err := newCore(workspace)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := first.CreateSession(ctx, nil)
	if err != nil {
		_ = first.Close(ctx)
		t.Fatal(err)
	}
	if err := first.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(workspace, filepath.Join(parent, "old")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatal(err)
	}

	var output strings.Builder
	if err := RunWithStreams([]string{"resume", "--rebind", saved.ID, "-C", workspace}, nil, &output, &output); err != nil {
		t.Fatalf("resume --rebind: %v\n%s", err, output.String())
	}
	if !strings.Contains(output.String(), "Conversation history was retained") {
		t.Fatalf("rebind output = %q", output.String())
	}
	reopened, err := newCore(workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close(ctx)
	if runtime, err := reopened.OpenSessionRuntime(ctx, saved.ID); err != nil {
		t.Fatalf("OpenSessionRuntime after CLI rebind: %v", err)
	} else {
		_ = runtime.Close(ctx)
	}
}

func TestLegacyWorkspaceStateIsRejected(t *testing.T) {
	writeUserProjectConfigForTest(t, `{"models":{"providers":{"host":{"protocol":"responses","baseURL":"http://127.0.0.1:1","apiKey":"test"}},"profiles":{"primary":{"provider":"host","model":"test"}},"defaultProfile":"primary"},"runtime":{}}`)
	ws := t.TempDir()
	legacyDir := filepath.Join(ws, ".lune")
	if err := os.MkdirAll(legacyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyDir, "lune.db"), []byte("legacy"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := newCore(ws)
	if err == nil || !strings.Contains(err.Error(), "legacy workspace state") {
		t.Fatalf("expected legacy workspace state error, got %v", err)
	}
	if strings.Contains(strings.ToLower(err.Error()), "lune migrate") {
		t.Fatalf("error must not mention lune migrate: %v", err)
	}
}
