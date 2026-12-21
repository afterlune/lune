//go:build !unix && !windows

package workspace

import "fmt"

func canonicalPlatformPath(cleaned string) (string, bool) {
	return cleaned, false
}

func workspaceFilesystemIdentity(canonical string) (string, error) {
	return "", fmt.Errorf("%w: platform cannot identify %q", ErrFilesystemIdentityUnsupported, canonical)
}
