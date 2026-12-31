package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/afterlune/lune/desktop/internal/platform"
)

type Workspace struct {
	ID, Path, Name, LastSessionID string
	IsOpen                        bool
	LastOpenedAt                  int64
	Sessions                      []WorkspaceSession
}
type WorkspaceSession struct {
	SessionID, Title, TaskStatus, ExecutionID string
	QueueCount                                int
	Archived                                  bool
}

// Local requests are window-independent service operations. Their documents
// travel through stdin only, and the helper's stderr is never surfaced.
func Local(ctx context.Context, exe, method string, params any, out any) error {
	if params == nil {
		params = Params{}
	}
	b, err := json.Marshal(params)
	if err != nil || len(b) > 2<<20 {
		return errors.New("invalid or oversized local request")
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if err = ctx.Err(); err != nil {
		return err
	}
	child, err := platform.Start(exe, "local-request", method)
	if err != nil {
		return err
	}
	defer child.Stop(time.Second)
	release := context.AfterFunc(ctx, func() { child.Stop(time.Second) })
	defer release()
	if _, err = io.Copy(child.In, bytes.NewReader(b)); err != nil {
		return errors.New("cannot send local request")
	}
	child.In.Close()
	const limit = 8 << 20
	reply, err := io.ReadAll(io.LimitReader(child.Out, limit+1))
	if err != nil || len(reply) > limit {
		return errors.New("invalid or oversized local response")
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-child.Done:
	}
	if !child.Success() || !json.Valid(reply) {
		return errors.New("local request failed · check configuration and workspace")
	}
	if out != nil && json.Unmarshal(reply, out) != nil {
		return errors.New("invalid local response")
	}
	return nil
}
