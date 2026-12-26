package a2a

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	core "github.com/afterlune/lune/app/internal/host"
)

func TestExistingSessionPermissionCeiling(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	p := &integrationProvider{block: true, entered: make(chan struct{})}
	c := integrationCore(t, p)
	ss, e := c.CreateSession(ctx, nil)
	if e != nil {
		t.Fatal(e)
	}
	if e = c.SetSessionPermissionMode(ctx, ss.ID, core.PermissionWorkspace); e != nil {
		t.Fatal(e)
	}
	if e = c.SetPermissionMode(core.PermissionReadOnly); e != nil {
		t.Fatal(e)
	}
	server := NewServer(NewCoreBackend(c), "")
	defer server.Close(ctx)
	input, _ := core.NewTaskInput("hold")
	_, e = server.submitTask(ctx, ss.ID, input)
	if e != nil {
		t.Fatal(e)
	}
	select {
	case <-p.entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	queue, e := c.QueuedTurns(ctx, ss.ID)
	if e != nil || len(queue) != 1 {
		t.Fatal(e)
	}
	var req struct {
		Mode  string `json:"permission_override"`
		Limit string `json:"permission_limit"`
	}
	if e = json.Unmarshal(queue[0].Request, &req); e != nil {
		t.Fatal(e)
	}
	t.Log("default", c.PermissionMode(), "effective", req.Mode, "ceiling", req.Limit)
	if req.Mode != "read-only" || req.Limit != "read-only" {
		t.Error("higher session setting inherited by service")
	}
}
