package main

import "golang.org/x/sys/windows"

// Flush the replacement as part of the same-directory move. A directory
// opened for reading on Windows cannot be flushed with os.File.Sync.
func publishLongReport(temp, path string) error {
	from, err := windows.UTF16PtrFromString(temp)
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(from, to, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}
