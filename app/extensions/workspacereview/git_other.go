//go:build !windows

package workspacereview

import "os/exec"

func configureGitWindow(*exec.Cmd) {}
