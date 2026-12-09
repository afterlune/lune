package settings

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/afterlune/lune"
)

type legacyUserEntry struct {
	source string
	name   string
}

func legacyUserEntries(home string) ([]legacyUserEntry, error) {
	var candidates []legacyUserEntry
	if root, err := os.UserConfigDir(); err == nil {
		for _, name := range []string{"config.json", "settings.db", "logs", "model-credentials"} {
			candidates = append(candidates, legacyUserEntry{filepath.Join(root, "lune", name), name})
		}
	}
	candidates = append(candidates, legacyUserEntry{
		filepath.Join(home, ".local", "share", "lune", "web-host"), "web-host",
	})
	var entries []legacyUserEntry
	for _, entry := range candidates {
		if _, err := os.Lstat(entry.source); err == nil {
			entries = append(entries, entry)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("inspect legacy user data %s: %w", entry.source, err)
		}
	}
	return entries, nil
}

// CheckUserDataMigration prevents startup from creating a fresh store over an
// installation that still has user data at the old location.
func CheckUserDataMigration() error {
	target, err := UserSettingsDirectory()
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(target, "config.json")); err == nil {
		return nil
	}
	entries, err := legacyUserEntries(filepath.Dir(target))
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		return fmt.Errorf("existing Lune user data found at %s. Stop older Lune processes and run lune migrate --user-data to use %s",
			entries[0].source, target)
	}
	return nil
}

// MigrateUserData takes a consistent copy while the old Lune processes are stopped.
func MigrateUserData(ctx context.Context) (string, error) {
	target, err := UserSettingsDirectory()
	if err != nil {
		return "", err
	}
	home := filepath.Dir(target)
	entries, err := legacyUserEntries(home)
	if err != nil {
		return "", err
	}
	if len(entries) == 0 {
		return "", errors.New("no legacy Lune user data found")
	}
	if err := checkMigrationTarget(target); err != nil {
		return "", err
	}
	stage, err := os.MkdirTemp(home, ".lune-migrate-")
	if err != nil {
		return "", fmt.Errorf("stage user data migration: %w", err)
	}
	defer os.RemoveAll(stage)
	for _, entry := range entries {
		destination := filepath.Join(stage, entry.name)
		switch entry.name {
		case "settings.db":
			err = snapshotSettingsDB(ctx, entry.source, destination)
		case "config.json":
			info, statErr := os.Lstat(entry.source)
			err = statErr
			if err == nil && !info.Mode().IsRegular() {
				err = errors.New("config.json must be a regular file")
			}
			if err == nil {
				err = copyLegacyUserEntry(ctx, entry.source, destination)
			}
		default:
			err = copyLegacyUserEntry(ctx, entry.source, destination)
		}
		if err != nil {
			return "", fmt.Errorf("copy %s: %w", entry.source, err)
		}
	}
	config := filepath.Join(stage, "config.json")
	if _, err := os.Stat(config); errors.Is(err, fs.ErrNotExist) {
		if err := os.WriteFile(config, []byte(lune.ExampleConfig()), 0600); err != nil {
			return "", fmt.Errorf("create default config.json: %w", err)
		}
	} else if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	// Recheck before publishing. Some filesystems require the destination
	// name to be unused. A nonempty directory cannot be removed here.
	if err := checkMigrationTarget(target); err != nil {
		return "", err
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("prepare user data destination %s: %w", target, err)
	}
	if err := os.Rename(stage, target); err != nil {
		return "", fmt.Errorf("publish migrated user data at %s: %w", target, err)
	}
	return target, nil
}

func checkMigrationTarget(target string) error {
	info, err := os.Lstat(target)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("migration destination %s is not a real directory", target)
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		return fmt.Errorf("migration destination is in use: %s", filepath.Join(target, entries[0].Name()))
	}
	return nil
}

func snapshotSettingsDB(ctx context.Context, source, destination string) error {
	info, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("settings database must be a regular file")
	}
	path := filepath.ToSlash(source)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	uri := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", destination); err != nil {
		return fmt.Errorf("snapshot settings database: %w", err)
	}
	return os.Chmod(destination, 0600)
}

func copyLegacyUserEntry(ctx context.Context, source, destination string) error {
	return filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		relative, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		target := filepath.Join(destination, relative)
		if entry.IsDir() {
			return os.Mkdir(target, 0700)
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("cannot copy non-regular entry %s", path)
		}
		input, err := os.Open(path)
		if err != nil {
			return err
		}
		defer input.Close()
		output, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(output, input)
		return errors.Join(copyErr, output.Close())
	})
}
