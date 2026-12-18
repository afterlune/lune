package app

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
	dir := t.TempDir()
	var out strings.Builder
	if err := RunWithStreams([]string{"resume", "-C", dir}, nil, &out, &out); err != nil || !strings.Contains(out.String(), "No saved sessions") {
		t.Fatal(out.String(), err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".lune")); !os.IsNotExist(err) {
		t.Fatal("created a workspace while browsing", err)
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
	db, err := sql.Open("sqlite", filepath.Join(dst, ".lune", "sessions.db"))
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
