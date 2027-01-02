package settings

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

func (s *Store) RecentWorkspaces() ([]RecentWorkspace, error) {
	rows, err := s.db.Query(`SELECT path, last_used FROM recent_workspaces ORDER BY last_used DESC LIMIT 12`)
	if err != nil {
		return nil, fmt.Errorf("read recent workspaces: %w", err)
	}
	defer rows.Close()
	var result []RecentWorkspace
	for rows.Next() {
		var item RecentWorkspace
		if err := rows.Scan(&item.Path, &item.LastUsed); err != nil {
			return nil, fmt.Errorf("read recent workspace: %w", err)
		}
		if info, err := os.Stat(item.Path); err == nil && info.IsDir() {
			result = append(result, item)
		}
	}
	return result, rows.Err()
}

// TUITheme returns the saved TUI theme mode. The boolean is false when no
// preference has been saved.
func (s *Store) TUITheme() (string, bool, error) {
	value, ok, err := s.setting(tuiThemeKey)
	if err != nil || !ok {
		return "", ok, err
	}
	switch value {
	case "auto", "dark", "light":
		return value, true, nil
	default:
		return "", false, fmt.Errorf("invalid saved TUI theme %q", value)
	}
}

// SaveTUITheme persists the TUI theme preference.
func (s *Store) SaveTUITheme(mode string) error {
	switch mode {
	case "auto", "dark", "light":
		return s.saveSetting(tuiThemeKey, mode)
	default:
		return fmt.Errorf("invalid TUI theme %q", mode)
	}
}

const upsertRecentWorkspace = `INSERT INTO recent_workspaces(path, last_used) VALUES (?, ?) ON CONFLICT(path) DO UPDATE SET last_used = excluded.last_used`

func (s *Store) TouchWorkspace(path string) error {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("resolve workspace path: %w", err)
	}
	info, err := os.Stat(absolute)
	if err != nil || !info.IsDir() {
		return fmt.Errorf("workspace directory is unavailable: %s", absolute)
	}
	if _, err := s.db.Exec(upsertRecentWorkspace, absolute, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return fmt.Errorf("save recent workspace: %w", err)
	}
	return nil
}

// KnownWorkspaces includes directories recorded before recent history stopped pruning.
func (s *Store) KnownWorkspaces(ctx context.Context, current string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT path FROM recent_workspaces UNION SELECT path FROM workspaces UNION SELECT workspace_key FROM command_toolchains`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	key, err := workspaceConfigKey(current)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{key: true}
	paths := []string{current}
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, err
		}
		if !filepath.IsAbs(path) {
			continue
		}
		key, err := workspaceConfigKey(path)
		if err == nil && !seen[key] {
			paths = append(paths, path)
			seen[key] = true
		}
	}
	return paths, rows.Err()
}
