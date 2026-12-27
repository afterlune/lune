//go:build windows

package mcp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

func configureMCPProcess(command *exec.Cmd) {
	command.WaitDelay = time.Second
}

func terminateMCPProcess(ctx context.Context, command *exec.Cmd, done <-chan struct{}) error {
	if command.Process == nil {
		return os.ErrProcessDone
	}
	if systemRoot := os.Getenv("SystemRoot"); systemRoot != "" {
		// A slow taskkill must leave time for the direct kill fallback,
		// Cmd.Wait and the blocked pipe goroutines to finish.
		shutdown := ctx
		if deadline, ok := ctx.Deadline(); ok {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, time.Until(deadline)/2)
			defer cancel()
		}
		taskkill := exec.CommandContext(ctx, filepath.Join(systemRoot, "System32", "taskkill.exe"), "/F", "/T", "/PID", strconv.Itoa(command.Process.Pid))
		taskkill.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		if err := taskkill.Run(); err == nil {
			return nil
		} else if killErr := command.Process.Kill(); killErr == nil || errors.Is(killErr, os.ErrProcessDone) {
			return nil
		} else {
			// taskkill may already have terminated the child while Wait is
			// still publishing the outcome. Only the waiter can confirm exit.
			select {
			case <-done:
				if command.ProcessState != nil {
					return nil
				}
			case <-shutdown.Done():
			}
			return errors.Join(fmt.Errorf("terminate MCP process tree: %w", err), killErr)
		}
	}
	err := command.Process.Kill()
	if errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return err
}
