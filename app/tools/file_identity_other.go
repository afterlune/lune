//go:build !windows && !linux && !darwin

package tools

import "os"

func fileIdentity(info os.FileInfo) string { return info.Name() }
