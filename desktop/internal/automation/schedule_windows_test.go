package automation

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afterlune/lune/app/extensions/workspace"
	"github.com/afterlune/lune/app/local"
	"github.com/afterlune/lune/desktop/internal/client"
	"github.com/afterlune/lune/desktop/internal/platform"
	"github.com/afterlune/lune/desktop/internal/testservice"
)

func TestCompetingSchedulers(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: "+`{"type":"response.completed","response":{"id":"r","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"scheduled"}]}],"usage":{"input_tokens":3,"output_tokens":5}}}`+"\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	svc := testservice.Start(t, server.URL)
	dir := t.TempDir()
	store := func() Store {
		db, err := platform.OpenPrivate(dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return Store{db}
	}
	a, b := store(), store()
	identity, err := workspace.FilesystemIdentity(svc.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	r := Rule{ID: "r1", Name: "Scheduled task", Workspace: svc.Workspace, Identity: identity, Model: "fixture", Prompt: "go", Frequency: "daily", Permission: "read-only", Budget: 100000, Enabled: true, Next: now}
	if err := a.Add(r); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for _, s := range []Store{a, b} {
		wg.Go(func() {
			_, err := s.Dispatch(t.Context(), svc.Core, "test", nil, now.Add(-time.Hour), now)
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	c, _, err := a.Load()
	if err != nil || len(c.Runs) != 1 || c.Runs[0].Execution == "" || !c.Rules[0].Next.After(now) {
		t.Fatal("unexpected claim", err)
	}
	peer, err := client.DialLocal(svc.Context, svc.Core, svc.Workspace, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	p := client.Params{"sessionId": c.Runs[0].Session, "executionId": c.Runs[0].Execution}
	if err := peer.Call(svc.Context, "turn.wait", p, nil); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 1 {
		t.Fatalf("expected one model request, got %d", requests.Load())
	}
	var perm client.Permission
	if err := peer.Call(svc.Context, "session.permission.get", client.Params{"sessionId": c.Runs[0].Session}, &perm); err != nil || perm.Mode != "read-only" {
		t.Fatal("wrong permission", err, perm.Mode)
	}
	rows, err := svc.Core.Tasks(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Reconcile(t.Context(), rows, time.Now()); err != nil {
		t.Fatal(err)
	}
	catalog, _, _ := b.Load()
	if catalog.Runs[0].Status != "completed" {
		t.Fatal(catalog.Runs[0].Status)
	}
	// Simulate a crash after Core committed the turn but before the UI
	// wrote the execution ID. A different task may have appeared since.
	if err := a.change(func(c *Catalog) error { c.Runs[0].Status = "unknown"; c.Runs[0].Execution = ""; return nil }); err != nil {
		t.Fatal(err)
	}
	expected := rows[0].ExecutionID
	rows[0].ExecutionID = "unrelated"
	if err := b.Reconcile(t.Context(), rows, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	catalog, _, _ = b.Load()
	if catalog.Runs[0].Execution != expected || catalog.Runs[0].Status != "completed" || requests.Load() != 1 {
		t.Fatal("incorrect recovered receipt")
	}
	r.ID = "missed"
	r.Next = now.Add(-2 * time.Hour)
	r.Frequency = "once"
	if err := a.Add(r); err != nil {
		t.Fatal(err)
	}
	missed, err := a.Dispatch(t.Context(), svc.Core, "test", nil, now.Add(-time.Minute), now)
	if err != nil || missed.Status != "missed" || requests.Load() != 1 {
		t.Fatal("missed run submitted", err)
	}
}

func TestScheduleClockAndEdits(t *testing.T) {
	dir := t.TempDir()
	db, err := platform.OpenPrivate(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := Store{db}
	now := time.Now()
	r := Rule{ID: "one", Name: "first", Workspace: dir, Identity: "local", Model: "test", Permission: "read-only", Prompt: "task", Frequency: "interval", Minutes: 5, Budget: 100, Next: now.Add(time.Second), Enabled: true}
	if err = s.Add(r); err != nil {
		t.Fatal(err)
	}
	c, _, err := s.read()
	if err != nil || c.delay(now) != time.Second || c.delay(now.Add(-time.Hour)) != 15*time.Second {
		t.Fatal("deadline", err)
	}
	updated := r
	updated.Name = "edited"
	updated.Next = now.Add(-2 * time.Minute)
	if err = s.Replace(r, updated); err != nil {
		t.Fatal(err)
	}
	for _, e := range []error{s.SetEnabled(r, false, now), s.Remove(r), s.Replace(r, r)} {
		if !errors.Is(e, platform.ErrStale) {
			t.Fatal("stale modification", e)
		}
	}
	if _, _, err = s.claim(now, now, &r); !errors.Is(err, platform.ErrStale) {
		t.Fatal("ran modified rule", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var missed Run
	s.RunClock(ctx, dir, nil, "test", now.Add(-time.Hour), nil, func(run Run, e error) { missed = run; err = e; cancel() })
	if err != nil || missed.Status != "missed" {
		t.Fatal("sleep", err, missed)
	}
	c, rev, err := s.read()
	if err != nil || !c.Rules[0].Next.Equal(now.Add(3*time.Minute)) || len(c.Runs) != 1 {
		t.Fatal("replayed missed deadline", err)
	}
	if err = s.SetEnabled(c.Rules[0], false, now); err != nil {
		t.Fatal(err)
	}
	c, after, err := s.read()
	if err != nil || after.rules == rev.rules || after.runs != rev.runs || c.Rules[0].Enabled {
		t.Fatal("rewrote receipts", err)
	}
	if _, _, err = s.claim(now, now, &c.Rules[0]); err != nil {
		t.Fatal(err)
	}
	_, end, err := s.read()
	if err != nil || end.rules != after.rules || end.runs == after.runs {
		t.Fatal("rewrote schedule", err)
	}
}

func TestClockOwnership(t *testing.T) {
	dir := t.TempDir()
	owner, err := local.TryScheduleOwner(dir)
	if err != nil || owner == nil {
		t.Fatal(err)
	}
	other, err := local.TryScheduleOwner(dir)
	if err != nil || other != nil {
		t.Error("second owner", err)
	}
	if err = owner.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := local.TryScheduleOwner(dir)
	if err != nil || next == nil {
		t.Fatal("failed to take over released lock", err)
	}
	next.Close()
}
