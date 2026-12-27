package workspace

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestFilesystemIdentityRejectsDevInodeWithoutReuseDiscriminator(t *testing.T) {
	if err := requireFilesystemReuseDiscriminator("/workspace", true); err != nil {
		t.Fatalf("strong identity rejected: %v", err)
	}
	if err := requireFilesystemReuseDiscriminator("/workspace", false); !errors.Is(err, ErrFilesystemIdentityUnsupported) {
		t.Fatalf("weak identity error = %v, want ErrFilesystemIdentityUnsupported", err)
	}
}

func TestStateDirIsDeterministicPureAndStableAcrossRecreate(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	parent := t.TempDir()
	dir := filepath.Join(parent, "My Project")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	got1, err := StateDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	got2, err := StateDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got1 != got2 {
		t.Fatalf("StateDir not deterministic: %q != %q", got1, got2)
	}
	if !strings.HasPrefix(got1, filepath.Join(home, ".lune", "workspaces")+string(os.PathSeparator)) {
		t.Fatalf("unexpected state dir location: %q", got1)
	}
	if _, err := os.Stat(got1); !os.IsNotExist(err) {
		t.Fatalf("StateDir must not create directories, stat err=%v", err)
	}

	// Symlink resolves to the same StateDir.
	link := filepath.Join(parent, "project-link")
	if err := os.Symlink(dir, link); err != nil {
		if runtime.GOOS != "windows" {
			t.Fatal(err)
		}
		// An unprivileged Windows account can create a directory junction
		// even when it cannot create a symbolic link.
		cmd := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", "project-link", "My Project")
		cmd.Dir = parent
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("create workspace junction: %v: %s", err, output)
		}
	}
	fromLink, err := StateDir(link)
	if err != nil {
		t.Fatal(err)
	}
	if fromLink != got1 {
		t.Fatalf("symlink StateDir mismatch: %q != %q", fromLink, got1)
	}

	// Different directories with the same basename get distinct StateDirs.
	other := filepath.Join(t.TempDir(), "My Project")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	gotOther, err := StateDir(other)
	if err != nil {
		t.Fatal(err)
	}
	if gotOther == got1 {
		t.Fatalf("distinct workspaces collided on StateDir %q", got1)
	}

	// Delete + recreate keeps the same StateDir (decoupled from dev/ino/gen).
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	afterRecreate, err := StateDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if afterRecreate != got1 {
		t.Fatalf("StateDir changed after recreate: %q != %q", afterRecreate, got1)
	}
}

func TestFilesystemIdentityStableAcrossWritesAndChangesOnRecreate(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "repo")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	id1, err := FilesystemIdentity(dir)
	if err != nil {
		if errors.Is(err, ErrFilesystemIdentityUnsupported) {
			t.Skip(err)
		}
		t.Fatal(err)
	}
	if id1 == "" {
		t.Fatal("expected non-empty filesystem identity")
	}
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	id2, err := FilesystemIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	if id1 != id2 {
		t.Fatalf("identity changed after writing file: %q != %q", id1, id2)
	}
	if _, err := FilesystemIdentity(filepath.Join(dir, "file.txt")); err == nil {
		t.Fatal("accepted a regular file as a workspace")
	}

	// Hold an old directory alive so the OS cannot immediately reuse its inode.
	moved := filepath.Join(parent, "repo-old")
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	id3, err := FilesystemIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	if id3 == id1 {
		t.Fatalf("expected different identity for recreated directory, both %q", id1)
	}

	// Non-existent path fails closed.
	if _, err := FilesystemIdentity(filepath.Join(parent, "missing")); err == nil {
		t.Fatal("expected error for missing directory")
	}
}

func TestFilesystemIdentityFailsWhenDirectoryCannotBeOpened(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if f, err := os.Open(dir); err == nil {
		f.Close()
		t.Skip("mode bits do not restrict directory access on this platform or account")
	}
	if _, err := FilesystemIdentity(dir); err == nil {
		t.Fatal("FilesystemIdentity succeeded for an unreadable directory")
	}
}
