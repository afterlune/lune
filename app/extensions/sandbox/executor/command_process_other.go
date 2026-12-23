//go:build !unix && !windows

package executor

import (
	"os/exec"
	"time"
)

func configureCommandProcess(command *exec.Cmd) {
	command.WaitDelay = time.Second
}
