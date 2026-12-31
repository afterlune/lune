package platform

import (
	"errors"
	"os"
	"path/filepath"
)

// Directory is separate from both the service and the Electron profile.
// In particular, do not open or migrate the previous credential store.
func Directory() string {
	dir, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(dir) {
		return ""
	}
	return filepath.Join(dir, ".lune", "native")
}

func WritePrivate(path string, b []byte) error {
	if !filepath.IsAbs(path) {
		return errors.New("no local preference directory")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".pending-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}
