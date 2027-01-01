// Package platform owns OS integration. Only launch helpers supplied with
// this application. Neither the workspace nor PATH selects the runtime.
package platform

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"github.com/afterlune/lune/app/local"
	"io"
	"os"
	"path/filepath"
	"runtime"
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
		if runtime.GOOS == "linux" && os.Getenv("APPIMAGE") != "" {
			dir, err = retainHelpers(dir, Directory())
			if err != nil {
				return Bundle{}, err
			}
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

func digest(path string) ([32]byte, error) {
	var sum [32]byte
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0111 == 0 {
		return sum, errors.New("missing or non-executable packaged helper")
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

// AppImage mounts disappear on exit. The embedded runtime must still
// be able to start its own sandbox, command workers and Engram afterwards.
// Publish the complete verified set at once and never replace a running set.
func retainHelpers(src, root string) (string, error) {
	if !filepath.IsAbs(root) {
		return "", errors.New("missing private application directory")
	}
	names := []string{"lune-pty", "lune-sandbox", "engram"}
	sums := make([][32]byte, len(names))
	index := sha256.New()
	for i, name := range names {
		sum, err := digest(filepath.Join(src, name))
		if err != nil {
			return "", err
		}
		sums[i] = sum
		index.Write(sum[:])
	}
	cache := filepath.Join(root, "helpers")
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
		for _, name := range names {
			if err := copyExecutable(filepath.Join(stage, name), filepath.Join(src, name)); err != nil {
				return "", err
			}
		}
		if err := os.Rename(stage, dst); err != nil {
			if _, other := os.Lstat(dst); other != nil {
				return "", err
			}
		}
	}
	st, err := os.Lstat(dst)
	if err != nil || !st.IsDir() {
		return "", errors.New("invalid helper directory")
	}
	for i, name := range names {
		sum, err := digest(filepath.Join(dst, name))
		if err != nil || sum != sums[i] {
			return "", errors.New("cached application helper does not match this AppImage")
		}
	}
	return dst, nil
}

func copyExecutable(target, path string) error {
	from, err := os.Open(path)
	if err != nil {
		return err
	}
	defer from.Close()
	to, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if err != nil {
		return err
	}
	_, err = io.Copy(to, from)
	if err == nil {
		err = to.Sync()
	}
	return errors.Join(err, to.Close())
}
