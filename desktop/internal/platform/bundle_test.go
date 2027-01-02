//go:build linux

package platform

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"golang.org/x/sys/unix"
)

func TestRetainAppImage(t *testing.T) {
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

func TestAppImageRetiresOnlyIdleVerifiedVersions(t *testing.T) {
	src, root := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(src, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, file := range imageFiles {
		if err := os.WriteFile(filepath.Join(src, file.name), []byte(file.name), file.mode); err != nil {
			t.Fatal(err)
		}
	}
	start := func(version string) (string, int) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(src, "lune-desktop"), []byte(version), 0700); err != nil {
			t.Fatal(err)
		}
		dir, fd, err := acquireAppImage(src, root)
		if err != nil {
			t.Fatal(err)
		}
		return dir, fd
	}
	a, fd1 := start("one")
	_, fd2 := start("one")
	b, fd3 := start("two")
	if !contains(filepath.Join(a, "bin"), "") {
		t.Fatal("active version retired")
	}
	unix.Close(fd1)
	unix.Close(fd3)
	if err := os.WriteFile(filepath.Join(b, "unknown"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	c, fd4 := start("three")
	unix.Close(fd4)
	if !contains(filepath.Join(a, "bin"), "") {
		t.Fatal("second lease ignored")
	}
	unix.Close(fd2)
	_, fd5 := start("four")
	defer unix.Close(fd5)
	for _, dir := range []string{a, c} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatal("idle cache retained", err)
		}
	}
	if !contains(filepath.Join(b, "bin"), "") {
		t.Fatal("unrecognized directory modified")
	}
}
