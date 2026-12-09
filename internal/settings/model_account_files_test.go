package settings

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestModelAccountFileSurvivesReopenWithoutKeyring(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("isolates the Linux Secret Service")
	}
	root := t.TempDir()
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+filepath.Join(root, "unavailable-bus"))
	dbPath := filepath.Join(root, "settings.db")
	ctx := context.Background()
	store, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	first := []byte(`{"token":"fixture-access","refresh":"fixture-refresh"}`)
	if err := store.EditModelAccount(ctx, "account", func([]byte) ([]byte, error) { return first, nil }); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(root, "model-credentials")
	assertMode := func(path string, want os.FileMode) {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != want {
			t.Fatalf("permissions for %s: %v, %v", path, info, err)
		}
	}
	assertMode(dir, 0700)
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 {
		t.Fatalf("credential files: %v, %v", files, err)
	}
	oldFile := files[0].Name()
	assertMode(filepath.Join(dir, oldFile), 0600)

	reopened, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	ids, err := reopened.ModelAccountIDs(ctx)
	if err != nil || len(ids) != 1 || ids[0] != "account" {
		t.Fatalf("reopened connections: %v, %v", ids, err)
	}
	for _, path := range []string{dbPath, dbPath + "-wal"} {
		if data, err := os.ReadFile(path); err == nil && bytes.Contains(data, []byte("fixture-refresh")) {
			t.Fatalf("credential leaked to %s", path)
		}
	}

	rotated := []byte(`{"token":"rotated-access","refresh":"rotated-refresh"}`)
	if err := reopened.EditModelAccount(ctx, "account", func(previous []byte) ([]byte, error) {
		if !bytes.Equal(previous, first) {
			t.Fatal("original connection was not restored")
		}
		return rotated, nil
	}); err != nil {
		t.Fatal(err)
	}
	files, err = os.ReadDir(dir)
	if err != nil || len(files) != 1 || files[0].Name() == oldFile {
		t.Fatalf("rotation did not replace the credential file: %v, %v", files, err)
	}
	assertMode(filepath.Join(dir, files[0].Name()), 0600)
	if err := store.EditModelAccount(ctx, "account", func(previous []byte) ([]byte, error) {
		if !bytes.Equal(previous, rotated) {
			t.Fatal("rotated connection was not restored")
		}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatalf("credential files after removal: %v, %v", files, err)
	}
}

func TestModelCredentialRejectsInsecurePaths(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("tests Unix file permissions")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "credentials")
	store := &Store{modelAccountDir: dir}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	ref := "cccccccccccccccccccccccccccccccc"
	path := filepath.Join(dir, ref+".json")
	if err := os.WriteFile(path, []byte("not-private"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.readModelCredentialFile(ref); err == nil {
		t.Fatal("read a file with unsafe permissions")
	}
	link := filepath.Join(root, "credentials-link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	store.modelAccountDir = link
	if err := store.writeModelCredentialFile("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", []byte("credential")); err == nil {
		t.Fatal("wrote through a symlinked credential directory")
	}
}
