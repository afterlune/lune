package workspace

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// ErrFilesystemIdentityUnsupported means the filesystem cannot distinguish a
// directory object from a later object that reuses the same location and inode.
var ErrFilesystemIdentityUnsupported = errors.New("workspace filesystem identity cannot prevent object reuse")

func requireFilesystemReuseDiscriminator(canonical string, strong bool) error {
	if !strong {
		return fmt.Errorf("%w: filesystem at %q provides neither generation nor birth time", ErrFilesystemIdentityUnsupported, canonical)
	}
	return nil
}

// CanonicalPath returns the absolute, symlink-resolved path for a workspace
// so state directory hashing, session records, and indexes share the same
// canonical path. On Darwin, F_GETPATH also canonicalizes on-disk casing on
// case-insensitive APFS while preserving distinct paths on case-sensitive
// volumes.
func CanonicalPath(workspace string) (string, error) {
	if strings.TrimSpace(workspace) == "" {
		return "", errors.New("workspace path is required")
	}
	abs, err := filepath.Abs(workspace)
	if err != nil {
		return "", err
	}
	cleaned := filepath.Clean(abs)
	if resolved, resolveErr := filepath.EvalSymlinks(cleaned); resolveErr == nil {
		resolved = filepath.Clean(resolved)
		if platformPath, ok := canonicalPlatformPath(resolved); ok {
			resolved = platformPath
		}
		return resolved, nil
	}
	// When the leaf does not exist yet, resolve the nearest existing ancestor
	// so parent symlinks are still canonicalized consistently.
	var suffix []string
	cur := cleaned
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return cleaned, nil
		}
		suffix = append(suffix, filepath.Base(cur))
		if resolved, resolveErr := filepath.EvalSymlinks(parent); resolveErr == nil {
			resolved = filepath.Clean(resolved)
			if platformPath, ok := canonicalPlatformPath(resolved); ok {
				resolved = platformPath
			}
			parts := make([]string, 0, len(suffix)+1)
			parts = append(parts, resolved)
			for i := len(suffix) - 1; i >= 0; i-- {
				parts = append(parts, suffix[i])
			}
			return filepath.Clean(filepath.Join(parts...)), nil
		}
		cur = parent
	}
}

// FilesystemIdentity returns an OS-backed identity for the directory object at
// workspace. It fails closed when the directory does not exist, is not a
// directory, or the platform cannot provide a filesystem identifier.
func FilesystemIdentity(workspace string) (string, error) {
	canonical, err := CanonicalPath(workspace)
	if err != nil {
		return "", err
	}
	return workspaceFilesystemIdentity(canonical)
}
