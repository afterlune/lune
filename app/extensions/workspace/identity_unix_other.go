//go:build unix && !linux && !darwin

package workspace

import "fmt"

func canonicalPlatformPath(cleaned string) (string, bool) {
	return cleaned, false
}

func workspaceFilesystemIdentity(canonical string) (string, error) {
	return "", fmt.Errorf("%w: platform filesystem probe for %q is not implemented", ErrFilesystemIdentityUnsupported, canonical)
}
