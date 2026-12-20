//go:build !unix && !windows

package tools

import (
	"os/exec"
	"time"
)

func configureCommandProcess(command *exec.Cmd) {
	command.WaitDelay = time.Second
}
