package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const maxWorkspaceSlugLen = 40

// UserDataDir returns the user-level Lune data directory (~/.lune).
func UserDataDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home directory: %w", err)
	}
	if strings.TrimSpace(home) == "" {
		return "", errors.New("user home directory is empty")
	}
	return filepath.Join(home, ".lune"), nil
}

// WorkspacesRootDir returns the directory holding per-workspace state under
// ~/.lune/workspaces.
func WorkspacesRootDir() (string, error) {
	userDir, err := UserDataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(userDir, "workspaces"), nil
}

// StateDir computes the user-scoped state directory for workspace under
// ~/.lune/workspaces/<slug>-<hash>. State location is intentionally decoupled
// from filesystem object identity (dev/ino/gen) so delete+recreate, remounts,
// and container rebuilds resolve to the same database while FilesystemIdentity
// separately enforces object-reuse protection when opening or running sessions.
// It does not create directories.
func StateDir(workspace string) (string, error) {
	canonical, err := CanonicalPath(workspace)
	if err != nil {
		return "", fmt.Errorf("resolve workspace path: %w", err)
	}
	root, err := WorkspacesRootDir()
	if err != nil {
		return "", err
	}
	return stateDirFor(root, canonical), nil
}

func stateDirFor(root, canonical string) string {
	pathKey := canonical
	if runtime.GOOS == "windows" {
		pathKey = strings.ToLower(pathKey)
	}
	sum := sha256.Sum256([]byte("workspace:" + pathKey))
	hashHex := hex.EncodeToString(sum[:8])
	slug := strings.ToLower(sanitizeWorkspaceSlug(filepath.Base(canonical)))
	return filepath.Join(root, slug+"-"+hashHex)
}

func sanitizeWorkspaceSlug(base string) string {
	var b strings.Builder
	b.Grow(len(base))
	lastDash := false
	for i := 0; i < len(base); i++ {
		c := base[i]
		isASCIIAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if isASCIIAlphaNum || c == '.' || c == '_' || c == '-' {
			b.WriteByte(c)
			lastDash = c == '-'
			continue
		}
		if !lastDash {
			b.WriteByte('-')
			lastDash = true
		}
	}
	slug := strings.Trim(b.String(), "-.")
	if len(slug) > maxWorkspaceSlugLen {
		slug = strings.Trim(slug[:maxWorkspaceSlugLen], "-.")
	}
	if slug == "" {
		return "workspace"
	}
	return slug
}
