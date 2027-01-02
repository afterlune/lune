package platform

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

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
	if raw, ok := os.LookupEnv(leaseFD); ok && os.Getenv("APPIMAGE") == "" {
		// The inherited descriptor pins this release across exec, even when the
		// last window closes and the host keeps running. Don't pass it to tools.
		os.Unsetenv(leaseFD)
		fd, err := strconv.Atoi(raw)
		if err != nil || fd < 3 {
			return errors.New("invalid AppImage lease")
		}
		self, err := os.Executable()
		if err != nil {
			return err
		}
		info, err := os.Stat(filepath.Dir(self))
		live, fdErr := os.Stat(fmt.Sprintf("/proc/self/fd/%d", fd))
		if err != nil || fdErr != nil || !os.SameFile(info, live) {
			return errors.New("unexpected AppImage lease")
		}
		unix.CloseOnExec(fd)
		return nil
	}
	if os.Getenv("APPIMAGE") == "" {
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if filepath.Base(exe) != "lune-desktop" {
		return errors.New("unexpected AppImage executable")
	}
	dir, fd, err := acquireAppImage(filepath.Dir(exe), Directory())
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err := os.Setenv(leaseFD, strconv.Itoa(fd)); err != nil {
		return err
	}
	os.Unsetenv("APPIMAGE")
	os.Unsetenv("APPDIR")
	return syscall.Exec(filepath.Join(dir, "lune-desktop"), os.Args, os.Environ())
}

var imageFiles = []struct {
	name string
	mode os.FileMode
}{
	{"lune-desktop", 0700}, {"bin/lune-pty", 0700}, {"bin/lune-sandbox", 0700}, {"bin/engram", 0700},
	{"libghostty-vt.so", 0600}, {"icon.png", 0600},
}

const leaseFD = "LUNE_APPIMAGE_LEASE_FD"

// Serialize publication and retirement only. Each running version holds
// a shared lock on its own directory until the process exits.
func acquireAppImage(src, root string) (string, int, error) {
	if !filepath.IsAbs(root) {
		return "", -1, errors.New("missing private application directory")
	}
	cache := filepath.Join(root, "appimages")
	if err := os.MkdirAll(cache, 0700); err != nil {
		return "", -1, err
	}
	lock, err := unix.Open(cache, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", -1, err
	}
	defer unix.Close(lock)
	if err = unix.Flock(lock, unix.LOCK_EX); err != nil {
		return "", -1, err
	}
	dir, err := retainAppImage(src, root)
	if err != nil {
		return "", -1, err
	}
	fd, err := unix.Open(dir, unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return "", -1, err
	}
	if err = unix.Flock(fd, unix.LOCK_SH); err != nil {
		unix.Close(fd)
		return "", -1, err
	}
	entries, _ := os.ReadDir(cache)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() && name != filepath.Base(dir) && len(name) == len("v1-")+64 && name[:3] == "v1-" {
			retireImage(filepath.Join(cache, name))
		}
	}
	return dir, fd, nil
}

func imageID(dir string) (string, error) {
	index := sha256.New()
	for _, file := range imageFiles {
		sum, err := digest(filepath.Join(dir, file.name), file.mode&0111 != 0)
		if err != nil {
			return "", err
		}
		index.Write(sum[:])
	}
	return fmt.Sprintf("v1-%x", index.Sum(nil)), nil
}

// Unmarked versions predate leases. Never remove them, unknown files or
// modified copies. A locked or incomplete release can wait for another start.
func retireImage(dir string) {
	fd, err := unix.Open(dir, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return
	}
	defer unix.Close(fd)
	if unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB) != nil {
		return
	}
	bin := filepath.Join(dir, "bin")
	st, err := os.Lstat(bin)
	if err != nil || !st.IsDir() {
		return
	}
	top, err := os.ReadDir(dir)
	if err != nil || len(top) != 4 {
		return
	}
	helpers, err := os.ReadDir(bin)
	if err != nil || len(helpers) != 3 {
		return
	}
	id, err := imageID(dir)
	if err != nil || filepath.Base(dir) != id {
		return
	}
	for _, file := range imageFiles {
		if os.Remove(filepath.Join(dir, file.name)) != nil {
			return
		}
	}
	_ = os.Remove(bin)
	_ = os.Remove(dir)
}

func retainAppImage(src, root string) (string, error) {
	if !filepath.IsAbs(root) {
		return "", errors.New("missing private application directory")
	}
	id, err := imageID(src)
	if err != nil {
		return "", err
	}
	cache := filepath.Join(root, "appimages")
	if err := os.MkdirAll(cache, 0700); err != nil {
		return "", err
	}
	dst := filepath.Join(cache, id)
	if _, err := os.Lstat(dst); errors.Is(err, os.ErrNotExist) {
		stage, err := os.MkdirTemp(cache, ".stage-")
		if err != nil {
			return "", err
		}
		defer os.RemoveAll(stage)
		if err := os.Mkdir(filepath.Join(stage, "bin"), 0700); err != nil {
			return "", err
		}
		for _, file := range imageFiles {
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
	if got, err := imageID(dst); err != nil || got != id {
		return "", errors.New("cached file does not match this AppImage")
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
