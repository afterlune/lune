//go:build unix && !linux && !darwin

package workspace

import (
	"fmt"

	"golang.org/x/sys/unix"
)

func canonicalPlatformPath(cleaned string) (string, bool) {
	return cleaned, false
}

func workspaceFilesystemIdentity(canonical string) (string, error) {
	fd, err := unix.Open(canonical, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", fmt.Errorf("open workspace directory %q: %w", canonical, err)
	}
	defer unix.Close(fd)

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return "", fmt.Errorf("stat workspace directory %q: %w", canonical, err)
	}
	return fmt.Sprintf("unix:%d:%d", uint64(st.Dev), uint64(st.Ino)), nil
}
