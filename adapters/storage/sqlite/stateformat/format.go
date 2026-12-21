// Package stateformat isolates execution upgrades from normal session execution.
package stateformat

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/afterlune/lune/adapters/storage/sqlite/session"
)

const Version = "4"
const DatabaseFile = "lune.db"
const CheckpointFile = "executions-v3.db"
const legacyCheckpointFile = "executions-v2.db"
const markerFile = "execution-format"
const lockFile = ".state.lock"

var ErrUpgradeRequired = errors.New("execution storage upgrade required; stop all Lune instances and run lune migrate --state-dir <directory>")

type Report struct {
	BackupDirectory string
	DiscardedTasks  int
	AlreadyCurrent  bool
}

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
// state with an embedded Core instance. Offline upgrades use the same lock.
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
			return ErrUpgradeRequired
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, name := range []string{"sessions.db", "checkpoints-v10.db", CheckpointFile, legacyCheckpointFile} {
		if info, err := os.Stat(filepath.Join(dir, name)); err == nil && info.Size() > 0 {
			return ErrUpgradeRequired
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return writeMarker(dir, false)
}

func writeMarker(dir string, replace bool) error {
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
	// The upgrader owns the exclusive state lock; absence after interruption is
	// deliberately treated as upgrade-required, so replacement is retry-safe.
	if replace {
		if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := os.Rename(name, target); err != nil {
		// Concurrent fresh opens may install the same marker first. On Windows
		// rename does not replace that file; never remove it under a shared lock.
		if !replace {
			if data, readErr := os.ReadFile(target); readErr == nil && strings.TrimSpace(string(data)) == Version {
				return nil
			}
		}
		return err
	}
	return nil
}

// Upgrade never converts graph checkpoints. Format 1 sessions are rewritten and
// their old work is discarded. Format 2 work is retained only when no active
// graph checkpoint remains; completed sessions remain available after cutover.
func Upgrade(ctx context.Context, dir string, transform func(json.RawMessage) (json.RawMessage, error)) (Report, error) {
	if ctx == nil || transform == nil {
		return Report{}, errors.New("context and session transformation are required")
	}
	if err := ctx.Err(); err != nil {
		return Report{}, err
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return Report{}, err
	}
	if _, err := os.Stat(dir); err != nil {
		return Report{}, err
	}
	lock, err := session.AcquireFileLock(filepath.Join(dir, lockFile))
	if err != nil {
		return Report{}, fmt.Errorf("stop all Core instances before upgrade: %w", err)
	}
	defer lock.Close()
	if data, err := os.ReadFile(filepath.Join(dir, markerFile)); err == nil {
		version := strings.TrimSpace(string(data))
		if version == Version {
			return upgradeFormat4SessionPayloads(ctx, dir, transform)
		}
		if version == "2" {
			if err := ensureNoLegacyGraphWork(ctx, filepath.Join(dir, legacyCheckpointFile)); err != nil {
				return Report{}, err
			}
			backup, err := backupSessions(ctx, dir)
			if err != nil {
				return Report{}, err
			}
			if err := writeMarker(dir, true); err != nil {
				return Report{BackupDirectory: backup}, err
			}
			return Report{BackupDirectory: backup}, nil
		}
		if version != "1" {
			return Report{}, fmt.Errorf("unsupported execution format %q; refusing downgrade", version)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return Report{}, err
	}
	path := filepath.Join(dir, "sessions.db")
	if _, err := os.Stat(path); err != nil {
		return Report{}, err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return Report{}, err
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	var hasSessions int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='sessions'`).Scan(&hasSessions); err != nil {
		return Report{}, err
	}
	var locks []*session.FileLock
	defer func() {
		for _, l := range locks {
			_ = l.Close()
		}
	}()
	if hasSessions > 0 {
		rows, err := db.QueryContext(ctx, `SELECT id FROM sessions`)
		if err != nil {
			return Report{}, err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return Report{}, err
			}
			ids = append(ids, id)
		}
		rowErr := errors.Join(rows.Err(), rows.Close())
		if rowErr != nil {
			return Report{}, rowErr
		}
		for _, id := range ids {
			l, err := session.AcquireSessionLock(dir, id)
			if err != nil {
				return Report{}, err
			}
			locks = append(locks, l)
		}
	}
	backup, err := os.MkdirTemp(dir, "upgrade-backup-")
	if err != nil {
		return Report{}, err
	}
	backupPath := filepath.Join(backup, "sessions.db")
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, backupPath); err != nil {
		return Report{}, fmt.Errorf("back up session storage: %w", err)
	}
	if err := os.Chmod(backupPath, 0600); err != nil {
		return Report{}, err
	}
	if err := db.Close(); err != nil {
		return Report{}, err
	}
	store, err := session.Open(path)
	if err != nil {
		return Report{BackupDirectory: backup}, err
	}
	defer store.Close()
	discarded, err := store.UpgradeExecutions(ctx, transform)
	report := Report{BackupDirectory: backup, DiscardedTasks: discarded}
	if err != nil {
		return report, err
	}
	if err := store.Close(); err != nil {
		return report, err
	}
	if err := writeMarker(dir, true); err != nil {
		return report, err
	}
	return report, nil
}

func backupSessions(ctx context.Context, dir string) (string, error) {
	path := filepath.Join(dir, "sessions.db")
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return "", err
	}
	db.SetMaxOpenConns(1)
	backup, err := os.MkdirTemp(dir, "upgrade-backup-")
	if err != nil {
		_ = db.Close()
		return "", err
	}
	backupPath := filepath.Join(backup, "sessions.db")
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, backupPath); err != nil {
		_ = db.Close()
		return backup, fmt.Errorf("back up session storage: %w", err)
	}
	if err := os.Chmod(backupPath, 0600); err != nil {
		_ = db.Close()
		return backup, err
	}
	if err := db.Close(); err != nil {
		return backup, err
	}
	return backup, nil
}

func ensureNoLegacyGraphWork(ctx context.Context, path string) error {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		return fmt.Errorf("legacy checkpoint path is not a file: %s", path)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return fmt.Errorf("inspect legacy task checkpoints: %w", err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	var tables int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='checkpoints'`).Scan(&tables); err != nil {
		return fmt.Errorf("inspect legacy task checkpoints: %w", err)
	}
	if tables == 0 {
		return nil
	}
	rows, err := db.QueryContext(ctx, `SELECT payload FROM checkpoints ORDER BY run_id`)
	if err != nil {
		return fmt.Errorf("inspect legacy task checkpoints: %w", err)
	}
	defer rows.Close()
	active := 0
	for rows.Next() {
		var payload []byte
		if err := rows.Scan(&payload); err != nil {
			return fmt.Errorf("inspect legacy task checkpoints: %w", err)
		}
		var header struct {
			Completed bool
		}
		if err := json.Unmarshal(payload, &header); err != nil {
			return fmt.Errorf("inspect legacy task checkpoints: %w", err)
		}
		if !header.Completed {
			active++
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("inspect legacy task checkpoints: %w", err)
	}
	if active > 0 {
		return fmt.Errorf("execution storage contains %d active or paused task(s); finish or cancel them with the previous Lune version before upgrading; no state was changed", active)
	}
	return nil
}

func upgradeFormat4SessionPayloads(ctx context.Context, dir string, transform func(json.RawMessage) (json.RawMessage, error)) (Report, error) {
	path := filepath.Join(dir, DatabaseFile)
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return Report{AlreadyCurrent: true}, nil
	} else if err != nil {
		return Report{}, err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return Report{}, err
	}
	db.SetMaxOpenConns(1)
	var hasSessions int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='sessions'`).Scan(&hasSessions); err != nil {
		_ = db.Close()
		return Report{}, err
	}
	if hasSessions == 0 {
		_ = db.Close()
		return Report{AlreadyCurrent: true}, nil
	}
	_ = db.Close()

	store, err := session.Open(path)
	if err != nil {
		return Report{}, err
	}
	needs, err := store.NeedsSessionPayloadUpgrade(ctx, transform)
	if err != nil {
		_ = store.Close()
		return Report{}, err
	}
	if !needs {
		_ = store.Close()
		return Report{AlreadyCurrent: true}, nil
	}
	if err := store.Close(); err != nil {
		return Report{}, err
	}

	db, err = sql.Open("sqlite", path)
	if err != nil {
		return Report{}, err
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	var locks []*session.FileLock
	defer func() {
		for _, l := range locks {
			_ = l.Close()
		}
	}()
	rows, err := db.QueryContext(ctx, `SELECT id FROM sessions`)
	if err != nil {
		return Report{}, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return Report{}, err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return Report{}, err
	}
	for _, id := range ids {
		l, err := session.AcquireSessionLock(dir, id)
		if err != nil {
			return Report{}, err
		}
		locks = append(locks, l)
	}
	backup, err := os.MkdirTemp(dir, "upgrade-backup-")
	if err != nil {
		return Report{}, err
	}
	backupPath := filepath.Join(backup, DatabaseFile)
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, backupPath); err != nil {
		return Report{}, fmt.Errorf("back up session storage: %w", err)
	}
	if err := os.Chmod(backupPath, 0600); err != nil {
		return Report{}, err
	}
	if err := db.Close(); err != nil {
		return Report{}, err
	}
	store, err = session.Open(path)
	if err != nil {
		return Report{BackupDirectory: backup}, err
	}
	defer store.Close()
	if _, err := store.UpgradeSessionPayloads(ctx, transform); err != nil {
		return Report{BackupDirectory: backup}, err
	}
	if err := store.Close(); err != nil {
		return Report{BackupDirectory: backup}, err
	}
	return Report{BackupDirectory: backup}, nil
}
