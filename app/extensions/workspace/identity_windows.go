//go:build windows

package workspace

import (
	"fmt"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

func canonicalPlatformPath(cleaned string) (string, bool) {
	// EvalSymlinks may leave directory junctions intact. Resolve the path
	// from the opened object so aliases share the same settings and state.
	handle, err := openWorkspaceHandle(cleaned)
	if err != nil {
		return cleaned, false
	}
	defer windows.CloseHandle(handle)
	buf := make([]uint16, windows.MAX_PATH)
	for {
		n, err := windows.GetFinalPathNameByHandle(handle, &buf[0], uint32(len(buf)), 0)
		if err != nil || n == 0 {
			return cleaned, false
		}
		if n >= uint32(len(buf)) {
			buf = make([]uint16, n+1)
			continue
		}
		path := windows.UTF16ToString(buf[:n])
		if unc, ok := strings.CutPrefix(path, "\\\\?\\UNC\\"); ok {
			path = "\\\\" + unc
		} else if local, ok := strings.CutPrefix(path, "\\\\?\\"); ok && len(filepath.VolumeName(local)) == 2 {
			path = local
		}
		return filepath.Clean(path), true
	}
}

func openWorkspaceHandle(canonical string) (windows.Handle, error) {
	ptr, err := windows.UTF16PtrFromString(canonical)
	if err != nil {
		return 0, err
	}
	return windows.CreateFile(
		ptr,
		0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
}

func workspaceFilesystemIdentity(canonical string) (string, error) {
	handle, err := openWorkspaceHandle(canonical)
	if err != nil {
		return "", fmt.Errorf("open workspace directory %q: %w", canonical, err)
	}
	defer windows.CloseHandle(handle)

	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return "", fmt.Errorf("stat workspace directory %q: %w", canonical, err)
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		return "", fmt.Errorf("workspace path %q is not a directory", canonical)
	}
	return fmt.Sprintf("windows:%x:%x:%x:%x:%x",
		info.VolumeSerialNumber,
		info.FileIndexHigh,
		info.FileIndexLow,
		info.CreationTime.HighDateTime,
		info.CreationTime.LowDateTime,
	), nil
}
