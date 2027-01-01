package platform

import (
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

func TestRetainAppImage(t *testing.T) {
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
	if err := os.Mkdir(filepath.Join(src, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"lune-desktop", "bin/lune-pty", "bin/lune-sandbox", "bin/engram", "libghostty-vt.so", "icon.png"} {
		write(src, name, name)
	}
	var wg sync.WaitGroup
	dirs := make([]string, 8)
	for i := range dirs {
		wg.Go(func() {
			dir, err := retainAppImage(src, root)
			if err != nil {
				t.Error(err)
				return
			}
			dirs[i] = dir
		})
	}
	wg.Wait()
	for _, dir := range dirs {
		if dir != dirs[0] || !contains(filepath.Join(dir, "bin"), "") {
			t.Fatal("incomplete or duplicate set")
		}
	}
	write(dirs[0], "bin/lune-sandbox", "different")
	if _, err := retainAppImage(src, root); err == nil {
		t.Fatal("changed helper accepted")
	}
	write(src, "bin/lune-sandbox", "new version")
	next, err := retainAppImage(src, root)
	if err != nil || next == dirs[0] {
		t.Fatal("release not isolated", err)
	}
	if err := os.RemoveAll(src); err != nil {
		t.Fatal(err)
	}
	if !contains(filepath.Join(next, "bin"), "") {
		t.Fatal("helpers disappeared after unmount")
	}
	for _, name := range []string{"lune-desktop", "libghostty-vt.so", "icon.png"} {
		if data, err := os.ReadFile(filepath.Join(next, name)); err != nil || string(data) != name {
			t.Fatal("missing runtime file", name)
		}
	}
}
