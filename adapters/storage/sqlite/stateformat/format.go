// Package stateformat guards the execution storage format and directory lock.
package stateformat

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/afterlune/lune/adapters/storage/sqlite/session"
)

const Version = "4"
const DatabaseFile = "lune.db"
const markerFile = "execution-format"
const lockFile = ".state.lock"

var ErrUnsupportedFormat = errors.New("unsupported execution storage format")

// Open holds a shared lifecycle lock until Core has closed all of its stores.
func Open(dir string) (*session.FileLock, error) {
	lock, err := session.AcquireSharedFileLock(filepath.Join(dir, lockFile))
	if err != nil {
		return nil, err
	}
	if err := check(dir); err != nil {
		_ = lock.Close()
		return nil, err
	}
	return lock, nil
}

// OpenExclusive prevents an independently managed Core process from sharing
// state with an embedded Core instance.
func OpenExclusive(dir string) (*session.FileLock, error) {
	lock, err := session.AcquireFileLock(filepath.Join(dir, lockFile))
	if err != nil {
		return nil, err
	}
	if err := check(dir); err != nil {
		_ = lock.Close()
		return nil, err
	}
	return lock, nil
}

func check(dir string) error {
	data, err := os.ReadFile(filepath.Join(dir, markerFile))
	if err == nil {
		if strings.TrimSpace(string(data)) != Version {
			return ErrUnsupportedFormat
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, name := range []string{"sessions.db", "checkpoints-v10.db", "executions-v3.db", "executions-v2.db"} {
		if info, err := os.Stat(filepath.Join(dir, name)); err == nil && info.Size() > 0 {
			return ErrUnsupportedFormat
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return writeMarker(dir)
}

func writeMarker(dir string) error {
	file, err := os.CreateTemp(dir, ".execution-format-")
	if err != nil {
		return err
	}
	name := file.Name()
	defer os.Remove(name)
	if _, err = file.WriteString(Version + "\n"); err == nil {
		err = file.Sync()
	}
	err = errors.Join(err, file.Close())
	if err != nil {
		return err
	}
	target := filepath.Join(dir, markerFile)
	if err := os.Rename(name, target); err != nil {
		// Concurrent fresh opens may install the same marker first. On Windows
		// rename does not replace that file; never remove it under a shared lock.
		if data, readErr := os.ReadFile(target); readErr == nil && strings.TrimSpace(string(data)) == Version {
			return nil
		}
		return err
	}
	return nil
}
