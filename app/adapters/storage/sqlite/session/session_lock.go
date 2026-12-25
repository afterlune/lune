package session

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/afterlune/lune/app/internal/filelock"
	"github.com/afterlune/lune/app/internal/host/storage"
)

// ErrSessionInUse indicates that another Core instance owns a session.
var ErrSessionInUse = storage.ErrSessionInUse

// AcquireSessionLock takes an exclusive process lock for sessionID.
func AcquireSessionLock(stateDir, sessionID string) (*filelock.FileLock, error) {
	if stateDir == "" || sessionID == "" {
		return nil, errors.New("state directory and session id are required")
	}
	dir := filepath.Join(stateDir, ".session-locks")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("create session lock directory: %w", err)
	}
	name := sha256.Sum256([]byte(sessionID))
	path := filepath.Join(dir, hex.EncodeToString(name[:])+".lock")
	lock, err := filelock.AcquireFileLock(path)
	if errors.Is(err, filelock.ErrFileLockInUse) {
		return nil, fmt.Errorf("%w: %s", ErrSessionInUse, sessionID)
	}
	if err != nil {
		return nil, err
	}
	return lock, nil
}
