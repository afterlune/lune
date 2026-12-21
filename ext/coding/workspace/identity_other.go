//go:build !unix && !windows

package workspace

import "fmt"

func canonicalPlatformPath(cleaned string) (string, bool) {
	return cleaned, false
}

func workspaceFilesystemIdentity(canonical string) (string, error) {
	return "", fmt.Errorf("workspace filesystem identity is not supported on this platform (%q)", canonical)
}
