// Package platform owns OS integration. Only launch helpers supplied with
// this application. Neither the workspace nor PATH selects the runtime.
package platform

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"syscall"

	"github.com/afterlune/lune/app/local"
)

type Bundle struct {
	Core                 *local.Host
	Sandbox, Engram, PTY string
}

func Locate() (Bundle, error) {
	exe, err := os.Executable()
	if err != nil {
		return Bundle{}, err
	}
	parent := filepath.Dir(exe)
	dirs := []string{filepath.Join(parent, "bin"), parent}
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	if runtime.GOOS == "darwin" && filepath.Base(parent) == "MacOS" {
		dirs = []string{filepath.Join(parent, "..", "Resources", "bin")}
	}
	for _, dir := range dirs {
		if !contains(dir, suffix) {
			continue
		}
		return Bundle{Engram: filepath.Join(dir, "engram"+suffix), Sandbox: filepath.Join(dir, "lune-sandbox"+suffix), PTY: filepath.Join(dir, "lune-pty"+suffix)}, nil
	}
	return Bundle{}, errors.New("missing Lune application helpers")
}
func contains(dir, suffix string) bool {
	for _, name := range []string{"lune-pty", "lune-sandbox", "engram"} {
		st, err := os.Lstat(filepath.Join(dir, name+suffix))
		if err != nil || !st.Mode().IsRegular() {
			return false
		}
	}
	return true
}

func digest(path string, executable bool) ([32]byte, error) {
	var sum [32]byte
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || executable && st.Mode().Perm()&0111 == 0 {
		return sum, errors.New("invalid packaged application file")
	}
	f, err := os.Open(path)
	if err != nil {
		return sum, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return sum, err
	}
	return [32]byte(h.Sum(nil)), nil
}

// StartAppImage leaves the mount before creating a window. Retaining only
// the helpers leaves executable and terminal pages backed by FUSE, which can
// fault with SIGBUS if the mount process dies while a task is running.
func StartAppImage() error {
	if runtime.GOOS != "linux" || os.Getenv("APPIMAGE") == "" {
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if filepath.Base(exe) != "lune-desktop" {
		return errors.New("unexpected AppImage executable")
	}
	dir, err := retainAppImage(filepath.Dir(exe), Directory())
	if err != nil {
		return err
	}
	os.Unsetenv("APPIMAGE")
	os.Unsetenv("APPDIR")
	return syscall.Exec(filepath.Join(dir, "lune-desktop"), os.Args, os.Environ())
}

func retainAppImage(src, root string) (string, error) {
	if !filepath.IsAbs(root) {
		return "", errors.New("missing private application directory")
	}
	files := []struct {
		name string
		mode os.FileMode
	}{
		{"lune-desktop", 0700}, {"bin/lune-pty", 0700}, {"bin/lune-sandbox", 0700}, {"bin/engram", 0700},
		{"libghostty-vt.so", 0600}, {"icon.png", 0600},
	}
	sums := make([][32]byte, len(files))
	index := sha256.New()
	for i, file := range files {
		sum, err := digest(filepath.Join(src, file.name), file.mode&0111 != 0)
		if err != nil {
			return "", err
		}
		sums[i] = sum
		index.Write(sum[:])
	}
	cache := filepath.Join(root, "appimages")
	if err := os.MkdirAll(cache, 0700); err != nil {
		return "", err
	}
	dst := filepath.Join(cache, fmt.Sprintf("%x", index.Sum(nil)))
	if _, err := os.Lstat(dst); errors.Is(err, os.ErrNotExist) {
		stage, err := os.MkdirTemp(cache, ".stage-")
		if err != nil {
			return "", err
		}
		defer os.RemoveAll(stage)
		if err := os.Mkdir(filepath.Join(stage, "bin"), 0700); err != nil {
			return "", err
		}
		for _, file := range files {
			if err := copyBundleFile(filepath.Join(stage, file.name), filepath.Join(src, file.name), file.mode); err != nil {
				return "", err
			}
		}
		if err := os.Rename(stage, dst); err != nil {
			if _, other := os.Lstat(dst); other != nil {
				return "", err
			}
		}
	}
	for _, dir := range []string{dst, filepath.Join(dst, "bin")} {
		st, err := os.Lstat(dir)
		if err != nil || !st.IsDir() {
			return "", errors.New("invalid application cache directory")
		}
	}
	for i, file := range files {
		sum, err := digest(filepath.Join(dst, file.name), file.mode&0111 != 0)
		if err != nil || sum != sums[i] {
			return "", errors.New("cached file does not match this AppImage")
		}
	}
	return dst, nil
}

func copyBundleFile(target, path string, mode os.FileMode) error {
	from, err := os.Open(path)
	if err != nil {
		return err
	}
	defer from.Close()
	to, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(to, from)
	if err == nil {
		err = to.Sync()
	}
	return errors.Join(err, to.Close())
}
