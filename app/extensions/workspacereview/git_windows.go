package workspacereview

import (
	"os/exec"
	"syscall"
)

func configureGitWindow(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true} }
