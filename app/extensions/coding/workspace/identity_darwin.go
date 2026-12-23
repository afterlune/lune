//go:build darwin

package workspace

import (
	"bytes"
	"fmt"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/unix"
)

func canonicalPlatformPath(cleaned string) (string, bool) {
	fd, err := unix.Open(cleaned, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return cleaned, false
	}
	defer unix.Close(fd)

	buf := make([]byte, 4096)
	if _, _, errno := unix.Syscall(unix.SYS_FCNTL, uintptr(fd), unix.F_GETPATH, uintptr(unsafe.Pointer(&buf[0]))); errno != 0 {
		return cleaned, false
	}
	if idx := bytes.IndexByte(buf, 0); idx >= 0 {
		buf = buf[:idx]
	}
	if len(buf) == 0 {
		return cleaned, false
	}
	return filepath.Clean(string(buf)), true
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
	return fmt.Sprintf("darwin:%d:%d:gen=%d:btime=%d.%d",
		uint64(st.Dev),
		uint64(st.Ino),
		uint64(st.Gen),
		st.Btim.Sec,
		st.Btim.Nsec,
	), nil
}
