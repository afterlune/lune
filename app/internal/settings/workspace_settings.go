package settings

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"time"

	codingworkspace "github.com/afterlune/lune/app/extensions/coding/workspace"
)

// LoadWorkspaceCommandToolchainPaths returns the explicitly authorized host
// toolchain roots for a workspace.
func (s *Store) LoadWorkspaceCommandToolchainPaths(workspace string) ([]string, bool, error) {
	if s == nil || s.db == nil {
		return nil, false, errors.New("settings store is closed")
	}
	key, err := workspaceAuthorizationKey(workspace)
	if err != nil {
		return nil, false, err
	}
	var encoded string
	err = s.db.QueryRow(`SELECT paths_json FROM command_toolchains WHERE workspace_key = ?`, key).Scan(&encoded)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read command toolchain paths: %w", err)
	}
	var paths []string
	if err := json.Unmarshal([]byte(encoded), &paths); err != nil {
		return nil, false, fmt.Errorf("decode command toolchain paths: %w", err)
	}
	return paths, true, nil
}

// SaveWorkspaceCommandToolchainPaths stores the authorized host toolchain roots for a workspace.
func (s *Store) SaveWorkspaceCommandToolchainPaths(workspace string, paths []string) error {
	if s == nil || s.db == nil {
		return errors.New("settings store is closed")
	}
	key, err := workspaceAuthorizationKey(workspace)
	if err != nil {
		return err
	}
	encodedPaths, err := json.Marshal(paths)
	if err != nil {
		return fmt.Errorf("encode command toolchain paths: %w", err)
	}
	updatedAt := time.Now().UTC().UnixNano()
	_, err = s.db.Exec(`
		INSERT INTO command_toolchains(workspace_key, paths_json, updated_at)
		VALUES(?, ?, ?)
		ON CONFLICT(workspace_key) DO UPDATE SET paths_json=excluded.paths_json, updated_at=excluded.updated_at
	`, key, string(encodedPaths), updatedAt)
	if err != nil {
		return fmt.Errorf("save command toolchain paths: %w", err)
	}
	return nil
}

func workspaceConfigKey(workspace string) (string, error) {
	if strings.TrimSpace(workspace) == "" {
		return "", errors.New("workspace path is required")
	}
	absolute, err := codingworkspace.CanonicalPath(workspace)
	if err != nil {
		return "", fmt.Errorf("resolve workspace path: %w", err)
	}
	if runtime.GOOS == "windows" {
		absolute = strings.ToLower(absolute)
	}
	return absolute, nil
}

// workspaceAuthorizationKey binds per-workspace permissions and toolchain grants
// to the live filesystem directory object so deleting and recreating the same
// path never inherits previous approvals.
func workspaceAuthorizationKey(workspace string) (string, error) {
	canonical, err := workspaceConfigKey(workspace)
	if err != nil {
		return "", err
	}
	fsID, err := codingworkspace.FilesystemIdentity(canonical)
	if err != nil {
		return "", fmt.Errorf("identify workspace for authorization: %w", err)
	}
	if strings.TrimSpace(fsID) == "" {
		return "", errors.New("workspace filesystem identity is empty")
	}
	return canonical + "\x00" + fsID, nil
}

const workspacePermissionKeyPrefix = "workspace.permission:"

func isValidWorkspacePermissionMode(mode string) bool {
	switch mode {
	case "read-only", "workspace", "full-access":
		return true
	default:
		return false
	}
}

// LoadWorkspacePermissionMode returns the persisted tool permission mode for a workspace.
func (s *Store) LoadWorkspacePermissionMode(workspace string) (string, bool, error) {
	if s == nil || s.db == nil {
		return "", false, errors.New("settings store is closed")
	}
	key, err := workspaceAuthorizationKey(workspace)
	if err != nil {
		return "", false, err
	}
	mode, found, err := s.setting(workspacePermissionKeyPrefix + key)
	if err != nil || !found {
		return "", false, err
	}
	if !isValidWorkspacePermissionMode(mode) {
		return "", false, nil
	}
	return mode, true, nil
}

// SaveWorkspacePermissionMode stores the selected tool permission mode for a workspace.
func (s *Store) SaveWorkspacePermissionMode(workspace, mode string) error {
	if s == nil || s.db == nil {
		return errors.New("settings store is closed")
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	if !isValidWorkspacePermissionMode(mode) {
		return fmt.Errorf("unknown permission mode %q", mode)
	}
	key, err := workspaceAuthorizationKey(workspace)
	if err != nil {
		return err
	}
	return s.saveSetting(workspacePermissionKeyPrefix+key, mode)
}
