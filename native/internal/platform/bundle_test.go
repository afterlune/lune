package platform

import (
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

func TestRetainHelpers(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("AppImage mounts are Linux only")
	}
	src, root := t.TempDir(), t.TempDir()
	write := func(dir, name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"lune-pty", "lune-core", "lune-sandbox", "engram"} {
		write(src, name, name)
	}
	var wg sync.WaitGroup
	dirs := make([]string, 8)
	for i := range dirs {
		wg.Go(func() {
			dir, err := retainHelpers(src, root)
			if err != nil {
				t.Error(err)
				return
			}
			dirs[i] = dir
		})
	}
	wg.Wait()
	for _, dir := range dirs {
		if dir != dirs[0] || !contains(dir, "") {
			t.Fatal("incomplete or duplicate set")
		}
	}
	write(dirs[0], "lune-sandbox", "different")
	if _, err := retainHelpers(src, root); err == nil {
		t.Fatal("changed helper accepted")
	}
	write(src, "lune-core", "new version")
	next, err := retainHelpers(src, root)
	if err != nil || next == dirs[0] {
		t.Fatal("release not isolated", err)
	}
	if err := os.RemoveAll(src); err != nil {
		t.Fatal(err)
	}
	if !contains(next, "") {
		t.Fatal("helpers disappeared after unmount")
	}
}
