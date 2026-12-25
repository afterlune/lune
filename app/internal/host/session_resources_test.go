package core

import (
	"context"
	"errors"
	"testing"
)

type testResources struct {
	busy    bool
	stopped int
}

var errResourceBusy = errors.New("busy background process")

func (r *testResources) RequireIdle(context.Context, string) error {
	if r.busy {
		return errResourceBusy
	}
	return nil
}
func (r *testResources) RestoreSession(context.Context, string) error { return nil }
func (r *testResources) StopSession(context.Context, string) error    { r.stopped++; return nil }

func TestSessionResourcesBlockDeleteAndRebind(t *testing.T) {
	c := newProgrammaticCore(t, &scriptedHostProvider{})
	ctx := t.Context()
	saved, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := &testResources{busy: true}
	c.resources = []SessionResources{r}
	if err = c.DeleteSession(ctx, saved.ID); !errors.Is(err, errResourceBusy) {
		t.Fatal(err)
	}
	if _, err = c.RebindSession(ctx, saved.ID); !errors.Is(err, errResourceBusy) {
		t.Fatal(err)
	}
	if _, err = c.GetSession(ctx, saved.ID); err != nil || r.stopped != 0 {
		t.Fatal("modified protected session", err)
	}
	r.busy = false
	if err = c.DeleteSession(ctx, saved.ID); err != nil {
		t.Fatal(err)
	}
}
