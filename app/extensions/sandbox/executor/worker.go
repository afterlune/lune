package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"

	"github.com/afterlune/lune/app/extensions/commands/worker"
)

// LaunchWorker uses the same trusted helper and environment as Execute.
// The supervisor in turn uses Execute, including all OS sandbox checks.
func (e SandboxedCommandExecutor) LaunchWorker(ctx context.Context, r worker.Request) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	helper, err := e.helperPath(r.Command.Workspace)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(r)
	if err != nil {
		return err
	}
	cmd := exec.Command(helper, "supervise")
	cmd.Env = sandboxHelperEnvironment()
	for _, key := range []string{"HOME", "XDG_CACHE_HOME"} {
		if v := os.Getenv(key); v != "" {
			cmd.Env = append(cmd.Env, key+"="+v)
		}
	}
	cmd.Stdin = bytes.NewReader(payload)
	ready, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	var ack [1]byte
	_, err = io.ReadFull(ready, ack[:])
	if err != nil || ack[0] != 1 {
		_ = cmd.Wait()
		return errors.New("sandbox supervisor failed to acquire command")
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
