package tools

import (
	"fmt"
	"os"
	"syscall"
)

func fileIdentity(info os.FileInfo) string {
	return fmt.Sprint(info.Sys().(*syscall.Win32FileAttributeData).CreationTime)
}
