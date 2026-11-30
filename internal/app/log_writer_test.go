package app

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func TestRotatingLogWriterCreatesFirstRunDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".lune", "agent.log")
	writer, err := newRotatingLogWriter(path, 1024, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte("first run\n")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	assertLogContents(t, path, "first run\n")
}

func TestRotatingLogWriterAppendsAndKeepsNewestBackups(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.log")
	writer, err := newRotatingLogWriter(path, 4, 2)
	if err != nil {
		t.Fatalf("newRotatingLogWriter: %v", err)
	}
	for _, record := range []string{"a\n", "b\n", "c\n", "d\n", "e\n", "f\n", "g\n"} {
		if _, err := writer.Write([]byte(record)); err != nil {
			t.Fatalf("Write(%q): %v", record, err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	assertLogContents(t, path, "g\n")
	assertLogContents(t, path+".1", "e\nf\n")
	assertLogContents(t, path+".2", "c\nd\n")
	if _, err := os.Stat(path + ".3"); !os.IsNotExist(err) {
		t.Fatalf("unexpected third backup: stat error = %v", err)
	}
}

func TestRotatingLogWriterReopensAndRotatesExistingOversizedLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.log")
	if err := os.WriteFile(path, []byte("old log"), 0600); err != nil {
		t.Fatal(err)
	}
	writer, err := newRotatingLogWriter(path, 4, 3)
	if err != nil {
		t.Fatalf("newRotatingLogWriter: %v", err)
	}
	if _, err := writer.Write([]byte("new\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	assertLogContents(t, path, "new\n")
	assertLogContents(t, path+".1", "old log")
}

func TestRotatingLogWriterAllowsOneOversizedRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.log")
	writer, err := newRotatingLogWriter(path, 4, 1)
	if err != nil {
		t.Fatalf("newRotatingLogWriter: %v", err)
	}
	if _, err := writer.Write([]byte("oversized")); err != nil {
		t.Fatalf("Write oversized record: %v", err)
	}
	if _, err := writer.Write([]byte("next")); err != nil {
		t.Fatalf("Write next record: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	assertLogContents(t, path, "next")
	assertLogContents(t, path+".1", "oversized")
}

func TestRotatingLogWriterSerializesConcurrentWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.log")
	writer, err := newRotatingLogWriter(path, 1<<20, 1)
	if err != nil {
		t.Fatalf("newRotatingLogWriter: %v", err)
	}
	const goroutines, writesPerGoroutine = 8, 100
	var wg sync.WaitGroup
	errs := make(chan error, goroutines*writesPerGoroutine)
	for worker := 0; worker < goroutines; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < writesPerGoroutine; i++ {
				if _, err := writer.Write([]byte("record\n")); err != nil {
					errs <- err
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent Write: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	want := goroutines * writesPerGoroutine
	if got := strings.Count(string(data), "record\n"); got != want {
		t.Fatalf("complete records = %d, want %d", got, want)
	}
}

func TestNewRotatingLogWriterReturnsOpenErrors(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "parent-is-a-file")
	if err := os.WriteFile(parent, []byte("occupied"), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(parent, "agent.log")
	if _, err := newRotatingLogWriter(path, 1024, 3); err == nil {
		t.Fatal("newRotatingLogWriter succeeded with a file as its parent")
	}
	if _, err := newRotatingLogWriter(filepath.Join(t.TempDir(), "agent.log"), 0, 3); err == nil {
		t.Fatal("newRotatingLogWriter accepted a non-positive size limit")
	}
}

func TestRotatingLogWriterRejectsSymlinkAndKeepsTargetUntouched(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.log")
	link := filepath.Join(dir, "agent.log")
	if err := os.WriteFile(target, []byte("private target"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := newRotatingLogWriter(link, 1024, 1); err == nil {
		t.Fatal("newRotatingLogWriter accepted a symlink")
	}
	assertLogContents(t, target, "private target")
}

func TestRotatingLogWriterRejectsSymlinkBackupDuringRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent.log")
	target := filepath.Join(t.TempDir(), "outside.log")
	if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path+".1"); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	writer, err := newRotatingLogWriter(path, 2, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte("new")); err == nil {
		t.Fatal("rotation accepted a symlink backup")
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	assertLogContents(t, target, "outside")
}

func TestRotatingLogWriterRejectsSymlinkDirectory(t *testing.T) {
	parent := t.TempDir()
	targetDirectory := t.TempDir()
	logDirectory := filepath.Join(parent, "logs")
	if err := os.Symlink(targetDirectory, logDirectory); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := newRotatingLogWriter(filepath.Join(logDirectory, "agent.log"), 1024, 1); err == nil {
		t.Fatal("newRotatingLogWriter accepted a symlink directory")
	}
	if _, err := os.Stat(filepath.Join(targetDirectory, "agent.log")); !os.IsNotExist(err) {
		t.Fatalf("log was created through symlink directory: stat error = %v", err)
	}
}

func TestRotatingLogWriterTightensExistingFilePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not expose POSIX permission bits")
	}
	path := filepath.Join(t.TempDir(), "agent.log")
	if err := os.WriteFile(path, []byte("existing"), 0666); err != nil {
		t.Fatal(err)
	}
	writer, err := newRotatingLogWriter(path, 1024, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0600 {
		t.Fatalf("log permissions = %04o, want 0600", got)
	}
}

func assertLogContents(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if got := string(data); got != want {
		t.Fatalf("contents of %s = %q, want %q", path, got, want)
	}
}
