//go:build linux

package workspace

import (
	"fmt"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

// FS_IOC_GETVERSION = _IOR('v', 1, long). On 64-bit Linux, sizeof(long) == sizeof(uintptr).
const fsIOCGetVersion = uintptr(0x80007601) | (unsafe.Sizeof(uintptr(0)) << 16)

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
	var b strings.Builder
	fmt.Fprintf(&b, "linux:%d:%d", uint64(st.Dev), uint64(st.Ino))

	// Pass a uintptr-sized slot so 64-bit kernels never write past the variable.
	var gen uintptr
	strongIdentity := false
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), fsIOCGetVersion, uintptr(unsafe.Pointer(&gen))); errno == 0 {
		fmt.Fprintf(&b, ":gen=%d", uint32(gen))
		strongIdentity = true
	}

	var stx unix.Statx_t
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_INO|unix.STATX_BTIME, &stx); err == nil {
		if stx.Mask&unix.STATX_BTIME != 0 {
			fmt.Fprintf(&b, ":btime=%d.%d", stx.Btime.Sec, stx.Btime.Nsec)
			strongIdentity = true
		}
	}
	if err := requireFilesystemReuseDiscriminator(canonical, strongIdentity); err != nil {
		return "", err
	}

	return b.String(), nil
}
