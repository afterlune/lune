//go:build unix

// Package detach starts helpers outside the launching terminal's process group.
package detach

import (
	"os/exec"
	"syscall"
)

func Configure(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }
