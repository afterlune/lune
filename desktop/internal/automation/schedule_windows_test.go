package automation

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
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

func TestScheduledModelMatchesWorkspaceDiagnostic(t *testing.T) {
	type endpoint struct {
		server       *httptest.Server
		lists, turns atomic.Int32
	}
	fixture := func(variable string) *endpoint {
		secret := rand.Text()
		t.Setenv(variable, secret)
		e := new(endpoint)
		e.server = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+secret {
				t.Error("wrong credential at provider")
				rw.WriteHeader(http.StatusUnauthorized)
				return
			}
			switch r.URL.Path {
			case "/api/models":
				e.lists.Add(1)
				fmt.Fprint(rw, `{"data":[{"id":"scheduled"}]}`)
			case "/api/responses":
				var req struct{ Model string }
				if json.NewDecoder(r.Body).Decode(&req) != nil || req.Model != "scheduled" {
					t.Error("unexpected model")
				}
				e.turns.Add(1)
				rw.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(rw, "data: "+`{"type":"response.completed","response":{"id":"r","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"checked"}]}],"usage":{"input_tokens":3,"output_tokens":5}}}`+"\n\ndata: [DONE]\n\n")
			default:
				t.Error("unexpected request path")
				http.NotFound(rw, r)
			}
		}))
		t.Cleanup(e.server.Close)
		return e
	}
	global, scoped := fixture("LUNE_TEST_GLOBAL_KEY"), fixture("LUNE_TEST_PROJECT_KEY")
	svc := testservice.Start(t, "http://127.0.0.1:1")
	ctx := svc.Context
	save := func(scope string, e *endpoint, variable string) {
		var cfg client.Config
		if err := svc.Core.Request(ctx, "config/get", client.Params{"scope": scope}, &cfg); err != nil {
			t.Fatal(err)
		}
		models := client.Params{"providers": client.Params{"fixture": client.Params{"protocol": "responses", "baseURL": e.server.URL + "/api", "apiKeyEnv": variable}}}
		if scope == "" {
			models["profiles"] = client.Params{"default": client.Params{"provider": "fixture", "model": "interactive"}, "chosen": client.Params{"provider": "fixture", "model": "scheduled"}}
			models["defaultProfile"] = "default"
		}
		if err := svc.Core.Request(ctx, "config/save", client.Params{"scope": scope, "revision": cfg.Revision, "document": client.Params{"models": models, "runtime": client.Params{}}}, nil); err != nil {
			t.Fatal(err)
		}
	}
	save("", global, "LUNE_TEST_GLOBAL_KEY")
	save(svc.Workspace, scoped, "LUNE_TEST_PROJECT_KEY")
	var source map[string]string
	if err := svc.Core.Request(ctx, "model/source", client.Params{"scope": svc.Workspace, "name": "chosen"}, &source); err != nil {
		t.Fatal(err)
	}
	if source["model"] != "scheduled" || source["origin"] != scoped.server.URL || source["providerSource"] != "workspace" || source["profileSource"] != "shared" || source["credentialSource"] != "environment" {
		t.Fatal("diagnostic mismatch")
	}
	for _, value := range source {
		if strings.Contains(value, "/api") || strings.Contains(value, "LUNE_TEST_") {
			t.Fatal("unsafe diagnostic")
		}
	}
	for _, tc := range []struct {
		scope string
		e     *endpoint
	}{{"", global}, {svc.Workspace, scoped}} {
		var test client.TestResult
		if err := svc.Core.Request(ctx, "providers/test", client.Params{"provider": "fixture", "scope": tc.scope}, &test); err != nil || !test.OK || tc.e.lists.Load() != 1 {
			t.Fatal("connection test mismatch", err)
		}
	}
	db, err := platform.OpenPrivate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := Store{Private: db}
	identity, err := workspace.FilesystemIdentity(svc.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	r := Rule{ID: "one", Name: "scheduled", Workspace: svc.Workspace, Identity: identity, Model: "chosen", Permission: "read-only", Prompt: "verify", Frequency: "once", Budget: 10000, Next: now, Enabled: true}
	if err := store.Add(r); err != nil {
		t.Fatal(err)
	}
	run, err := store.Dispatch(ctx, svc.Core, "test", nil, now.Add(-time.Minute), now)
	if err != nil || run.Execution == "" {
		t.Fatal("schedule admission", err)
	}
	peer, err := client.DialLocal(ctx, svc.Core, svc.Workspace, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	if err := peer.Call(ctx, "turn.wait", client.Params{"sessionId": run.Session, "executionId": run.Execution}, nil); err != nil {
		t.Fatal(err)
	}
	if scoped.turns.Load() != 1 || global.turns.Load() != 0 {
		t.Fatal("unexpected provider used by scheduler")
	}
}

func TestClockCrashAfterClaim(t *testing.T) {
	const key = "LUNE_TEST_SCHEDULE_EXIT_DIR"
	const claimed = 44
	now := time.Now()
	if dir := os.Getenv(key); dir != "" {
		owner, err := local.TryScheduleOwner(dir)
		if err != nil || owner == nil {
			t.Fatal("owner", err)
		}
		defer owner.Close()
		db, err := platform.OpenPrivate(dir)
		if err != nil {
			t.Fatal(err)
		}
		store := Store{db}
		rule := Rule{ID: "once", Name: "once", Model: "fixture", Permission: "read-only", Workspace: dir, Identity: "test", Prompt: "task", Budget: 100, Frequency: "once", Enabled: true, Next: now}
		if err = store.Add(rule); err != nil {
			t.Fatal(err)
		}
		if _, run, err := store.claim(now, now.Add(-time.Minute), nil); err != nil || run.ID == "" {
			t.Fatal("claim", err)
		}
		os.Exit(claimed)
	}
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestClockCrashAfterClaim$")
	cmd.Env = append(os.Environ(), key+"="+dir)
	err := cmd.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != claimed {
		t.Fatal("claiming child", err)
	}
	owner, err := local.TryScheduleOwner(dir)
	if err != nil || owner == nil {
		t.Fatal("takeover", err)
	}
	defer owner.Close()
	db, err := platform.OpenPrivate(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := Store{db}
	if err = s.Reconcile(ctx, nil, now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.claim(now.Add(3*time.Minute), now, nil); !errors.Is(err, errNoWork) {
		t.Fatal("reclaimed stale deadline")
	}
	c, _, err := s.Load()
	if err != nil || len(c.Runs) != 1 || c.Runs[0].Status != "failed" || c.Rules[0].Enabled {
		t.Fatal("unsettled pre-session claim", err)
	}
}

func TestMissingAutomationReceiptStaysUnconfirmed(t *testing.T) {
	svc := testservice.Start(t, "http://127.0.0.1:1")
	peer, err := client.DialLocal(t.Context(), svc.Core, svc.Workspace, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	var session client.Session
	if err := peer.Call(t.Context(), "session.create", client.Params{"interactive": false}, &session); err != nil {
		t.Fatal(err)
	}
	db, err := platform.OpenPrivate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := Store{db}
	now := time.Now()
	if err = s.change(func(c *Catalog) error {
		c.record(Run{RuleID: "delayed", ID: client.ID(), Session: session.ID, Started: now, Workspace: svc.Workspace, Status: "unknown"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err = s.Reconcile(t.Context(), nil, now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	c, _, err := s.Load()
	if err != nil || len(c.Runs) != 1 || c.Runs[0].Status != "unknown" || !c.busy("delayed") {
		t.Fatal("absence of receipt treated as failure", err)
	}
}
