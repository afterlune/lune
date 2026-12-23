//go:build windows

package workspace

import (
	"fmt"

	"golang.org/x/sys/windows"
)

func canonicalPlatformPath(cleaned string) (string, bool) {
	return cleaned, false
}

func workspaceFilesystemIdentity(canonical string) (string, error) {
	ptr, err := windows.UTF16PtrFromString(canonical)
	if err != nil {
		return "", err
	}
	handle, err := windows.CreateFile(
		ptr,
		0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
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
