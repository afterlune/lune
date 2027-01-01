package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afterlune/lune/app/local"
	"github.com/afterlune/lune/desktop/internal/testservice"
)

// Exercise an embedded runtime and a deliberately
// delayed provider. HOME and all platform-specific state roots are private.
func TestAcceptedTurnOutlivesClient(t *testing.T) {
	ctx := t.Context()
	var calls atomic.Int32
	started := make(chan struct{}, 1)
	gate := make(chan struct{})
	resume := sync.OnceFunc(func() { close(gate) })
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		case <-ctx.Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: "+`{"type":"response.output_text.delta","delta":"Completed"}`+"\n\ndata: "+`{"type":"response.completed","response":{"id":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Completed"}]}],"usage":{"input_tokens":4,"output_tokens":1}}}`+"\n\ndata: [DONE]\n\n")
	}))
	defer provider.Close()
	defer resume()
	svc := testservice.Start(t, provider.URL)
	home, workspace, helper := svc.Home, svc.Workspace, svc.Core
	testContext := svc.Context
	var err error
	dial := func() *Client {
		c, err := DialLocal(testContext, helper, workspace, "test")
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	first := dial()
	defer first.Close()
	var session Session
	if err = first.Call(ctx, "session.create", Params{"interactive": true}, &session); err != nil {
		t.Fatal(err)
	}
	ref := Reference{Source: session.ID, Action: "turn.submit", ID: ID()}
	j := NewJournal(home, "", first.Hello.WorkspaceKey)
	if err = j.Save(ref); err != nil {
		t.Fatal(err)
	}
	args := Params{"input": "Test background work", "submissionId": ref.ID, "sessionId": ref.Source, "mode": "start_if_idle"}
	// Abandon the response deliberately. Only a fresh lookup can settle it.
	sent := make(chan error, 1)
	go func() { sent <- first.Call(ctx, ref.Action, args, nil) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	first.Close()
	<-sent
	second := dial()
	defer second.Close()
	j = NewJournal(home, "", second.Hello.WorkspaceKey)
	refs, err := j.Pending()
	if err != nil || len(refs) != 1 || refs[0] != ref {
		t.Fatalf("lost pending identity %v", err)
	}
	result := Lookup(ctx, second, refs[0])
	if result.Status != "accepted" || result.SessionID != session.ID {
		t.Fatal(result)
	}
	resume()
	if err = second.Call(ctx, "turn.wait", Params{"executionId": result.ExecutionID, "sessionId": session.ID}, nil); err != nil {
		t.Fatal(err)
	}
	view, err := LoadView(ctx, second, session.ID, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if view.LastResult.Status != "completed" || len(view.Entries) != 2 || calls.Load() != 1 {
		t.Fatalf("status %s · %d entries · %d requests", view.LastResult.Status, len(view.Entries), calls.Load())
	}
	if view.Cursor == 0 || len(view.Session.UsageRequests) == 0 || view.Session.UsageRequests[0].Timing.StartedAtMs <= 0 {
		t.Fatal("missing persisted timing")
	}
	events, err := Trajectory(ctx, second, session.ID, 0, view.Cursor)
	if err != nil || len(events) < 2 || events[0].Kind != "task_started" || events[len(events)-1].Kind != "task_finished" {
		t.Fatalf("trajectory events: %+v, err=%v", events, err)
	}
	if err := second.Call(ctx, "session.trajectory", Params{"sessionId": session.ID, "through": view.Cursor, "after": view.Cursor}, nil); err == nil {
		t.Fatal("accepted empty range")
	}
	tasks, err := helper.Tasks(ctx)
	if err != nil || len(tasks) != 1 || tasks[0].Status != "completed" || tasks[0].ExecutionID != result.ExecutionID || tasks[0].Tokens != 5 || tasks[0].Started.IsZero() {
		t.Fatalf("task center %+v err=%v", tasks, err)
	}
	var index []Workspace
	if err := helper.Request(ctx, "index", nil, &index); err != nil || len(index) != 1 || len(index[0].Sessions) != 1 || index[0].Sessions[0].SessionID != session.ID {
		t.Fatalf("index missing session: %v", err)
	}
	var settings json.RawMessage
	if err := helper.Request(ctx, "config/get", Params{"scope": ""}, &settings); err != nil || len(settings) == 0 {
		t.Fatal("no shared profile", err)
	}
	closeSpace := func() error {
		return helper.Request(ctx, "close-workspace", Params{"id": index[0].ID}, nil)
	}
	if err := closeSpace(); err == nil {
		t.Fatal("closed a workspace still in use")
	}
	for _, peer := range []*Client{first, second} {
		if err := peer.Detach(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := closeSpace(); err != nil {
		t.Fatalf("close after detach: %v", err)
	}
}

// The child runs with the same isolated home, on the other side of the OS
// session lock. No endpoint, proxy or shared Go object connects these hosts.
func TestIndependentHosts(t *testing.T) {
	const env = "LUNE_TEST_LOCKED_SESSION"
	if id := os.Getenv(env); id != "" {
		ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
		defer cancel()
		host, err := local.Open(os.Getenv("LUNE_TEST_SANDBOX"), os.Getenv("LUNE_TEST_ENGRAM"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := host.Close(ctx); err != nil {
				t.Error(err)
			}
		}()
		c, err := DialLocal(ctx, host, os.Getenv("LUNE_TEST_WORKSPACE"), "test")
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		updates := make(chan Update, 8)
		c.Watch(ctx, id, nil, func(u Update) { updates <- u })
		for {
			select {
			case u := <-updates:
				if u.State == "syncing" {
					continue
				}
				if u.State != "occupied" || u.View == nil || len(u.View.Entries) != 2 || u.View.Draft != nil || len(u.View.Pending) != 0 {
					t.Fatalf("expected committed history only, got %q: %v", u.State, u.Err)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			break
		}
		tasks, err := host.Tasks(ctx)
		if err != nil {
			t.Fatal(err)
		}
		occupied := false
		for _, task := range tasks {
			if task.SessionID == id && task.Status == "running" && task.Occupied {
				occupied = true
			}
		}
		if !occupied {
			t.Fatal("dashboard missed the other process's active session")
		}
		if err = c.Call(ctx, "session.setTitle", Params{"sessionId": id, "title": "collision"}, nil); err == nil {
			t.Fatal("edited a session owned by another process")
		}
		if err = c.Call(ctx, "turn.submit", Params{"input": "rejected", "sessionId": id, "submissionId": ID()}, nil); err == nil {
			t.Fatal("submitted to a session owned by another process")
		}
		var other Session
		if err = c.Call(ctx, "session.create", Params{"interactive": true}, &other); err != nil {
			t.Fatal(err)
		}
		var turn struct{ ExecutionID string }
		if err = c.Call(ctx, "turn.submit", Params{"input": "independent", "sessionId": other.ID, "submissionId": ID()}, &turn); err != nil {
			t.Fatal(err)
		}
		if err = c.Call(ctx, "turn.wait", Params{"sessionId": other.ID, "executionId": turn.ExecutionID}, nil); err != nil {
			t.Fatal(err)
		}
		return
	}

	var calls atomic.Int32
	held, release := make(chan struct{}), make(chan struct{})
	opened := sync.OnceFunc(func() { close(release) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.NotFound(w, r)
			return
		}
		step := calls.Add(1)
		if step == 2 {
			close(held)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: "+`{"type":"response.completed","response":{"id":"test-%d","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Complete"}]}],"usage":{"input_tokens":6,"output_tokens":1}}}`+"\n\ndata: [DONE]\n\n", step)
	}))
	defer server.Close()
	defer opened()
	svc := testservice.Start(t, server.URL)
	ctx := svc.Context
	c, err := DialLocal(ctx, svc.Core, svc.Workspace, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var s Session
	if err = c.Call(ctx, "session.create", Params{"interactive": true}, &s); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		var turn struct{ ExecutionID string }
		if err = c.Call(ctx, "turn.submit", Params{"sessionId": s.ID, "input": "work", "submissionId": ID()}, &turn); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if err = c.Call(ctx, "turn.wait", Params{"sessionId": s.ID, "executionId": turn.ExecutionID}, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	select {
	case <-held:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	c.Close()
	drained := make(chan error, 1)
	go func() { drained <- svc.Core.Close(ctx) }()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(svc.Bin, "lune-sandbox"+filepath.Ext(svc.PTY))
	child := exec.CommandContext(ctx, exe, "-test.run=^TestIndependentHosts$")
	child.Env = append(os.Environ(), env+"="+s.ID, "LUNE_TEST_WORKSPACE="+svc.Workspace, "LUNE_TEST_SANDBOX="+helper, "LUNE_TEST_ENGRAM="+filepath.Join(svc.Bin, "engram"+filepath.Ext(helper)))
	if out, err := child.CombinedOutput(); err != nil {
		t.Fatalf("second host: %v: %s", err, out)
	}
	select {
	case err := <-drained:
		t.Fatalf("closed while executing: %v", err)
	default:
	}
	opened()
	if err = <-drained; err != nil {
		t.Fatal(err)
	}
	next, err := local.Open(helper, filepath.Join(svc.Bin, "engram"+filepath.Ext(helper)))
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close(ctx)
	again, err := DialLocal(ctx, next, svc.Workspace, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	view, err := LoadView(ctx, again, s.ID, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if view.LastResult.Status != "completed" || len(view.Entries) != 4 || calls.Load() != 3 {
		t.Fatalf("after detach: status=%q entries=%d calls=%d", view.LastResult.Status, len(view.Entries), calls.Load())
	}
	if _, err = os.Stat(filepath.Join(svc.Home, ".lune", "local")); !os.IsNotExist(err) {
		t.Fatal("a host created a service directory")
	}
}

func TestIsolationReviewAndPublication(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	svc := testservice.Start(t, "http://127.0.0.1:1")
	ctx := svc.Context
	t.Setenv("XDG_CACHE_HOME", filepath.Join(svc.Home, "cache"))
	t.Setenv("LOCALAPPDATA", filepath.Join(svc.Home, "cache"))
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = svc.Workspace
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
	}
	write := func(dir, name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0644); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q")
	write(svc.Workspace, "a.txt", "head")
	git("add", "a.txt")
	git("-c", "user.name=Fixture", "-c", "user.email=test@example.invalid", "commit", "-qm", "initial")
	write(svc.Workspace, "a.txt", "my own changes\n")
	write(svc.Workspace, "b.txt", "untracked")
	c, err := DialLocal(ctx, svc.Core, svc.Workspace, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	s := c.Local()
	tree, err := s.CreateIsolation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	list, err := svc.Core.Isolations(ctx)
	if err != nil || len(list) != 1 || list[0].ID != tree.ID {
		t.Fatal(list, err)
	}
	files, err := s.IsolationChanges(ctx, tree.ID)
	if err != nil || len(files) != 0 {
		t.Fatal(files, err)
	}
	write(tree.Tree, "a.txt", "edited\n")
	write(tree.Tree, "b.txt", "new")
	write(tree.Tree, "c.txt", "created")
	write(svc.Workspace, "b.txt", "external")
	files, err = s.IsolationChanges(ctx, tree.ID)
	if err != nil || len(files) != 3 {
		t.Fatal(files, err)
	}
	v, err := s.PreviewIsolation(ctx, tree.ID, files[0])
	if err != nil || v.Before != "my own changes\n" || v.After != "edited\n" {
		t.Fatal(v, err)
	}
	if err := s.ApplyIsolation(ctx, tree.ID, files[1]); err == nil {
		t.Fatal("overwrote manual edits")
	}
	write(tree.Tree, "a.txt", "later")
	if err := s.ApplyIsolation(ctx, tree.ID, v); err == nil {
		t.Fatal("accepted changed preview")
	}
	if data, _ := os.ReadFile(filepath.Join(svc.Workspace, "a.txt")); string(data) != "my own changes\n" {
		t.Fatal("original was modified")
	}
	files, err = s.IsolationChanges(ctx, tree.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range []int{0, 2} {
		if err := s.ApplyIsolation(ctx, tree.ID, files[i]); err != nil {
			t.Fatal(err)
		}
		before, _ := os.Stat(filepath.Join(svc.Workspace, files[i].Path))
		if err := s.ApplyIsolation(ctx, tree.ID, files[i]); err != nil {
			t.Fatal(err)
		}
		after, _ := os.Stat(filepath.Join(svc.Workspace, files[i].Path))
		if !os.SameFile(before, after) {
			t.Fatal("double publication")
		}
	}
	if err := s.DiscardIsolation(ctx, tree.ID, ""); err == nil {
		t.Fatal("missing confirmation")
	}
	isolated, err := DialLocal(ctx, svc.Core, tree.Tree, "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DiscardIsolation(ctx, tree.ID, tree.ID); err == nil {
		t.Fatal("removed live workspace")
	}
	if err := isolated.Detach(ctx); err != nil {
		t.Fatal(err)
	}
	var spaces []Workspace
	if err := svc.Core.Request(ctx, "index", nil, &spaces); err != nil {
		t.Fatal(err)
	}
	for _, sp := range spaces {
		if sp.Path == tree.Tree {
			if err := svc.Core.Request(ctx, "close-workspace", Params{"id": sp.ID}, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := s.DiscardIsolation(ctx, tree.ID, tree.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tree.Tree); !os.IsNotExist(err) {
		t.Fatal("tree not removed")
	}
}

// Parallel tasks edit both disjoint files and one common file. Reviewers may
// independently accept a file, but must re-read conflicting proposals.
func TestIndependentCheckoutTasks(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("Git unavailable")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	var turns [2]atomic.Int32
	both := make(chan struct{})
	var arrived atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		i := 0
		if bytes.Contains(raw, []byte("right-job")) {
			i = 1
		}
		name := []string{"left", "right"}[i]
		var output []Params
		switch turns[i].Add(1) {
		case 1:
			if arrived.Add(1) == 2 {
				close(both)
			}
			select {
			case <-both:
			case <-r.Context().Done():
				return
			case <-time.After(6 * time.Second):
				t.Error("checkouts did not run concurrently")
				return
			}
			for j, path := range []string{"shared.txt", name + ".txt"} {
				args, _ := json.Marshal(Params{"path": path, "edits": []Params{{"old_text": "baseline", "new_text": name}}})
				output = append(output, Params{"type": "function_call", "name": "edit_file", "call_id": fmt.Sprint("edit-", j), "arguments": string(args)})
			}
		case 2:
			output = []Params{{"type": "message", "role": "assistant", "content": []Params{{"type": "output_text", "text": "ready"}}}}
		default:
			t.Error("unexpected extra task request")
			http.Error(w, "unexpected", 400)
			return
		}
		data, _ := json.Marshal(Params{"type": "response.completed", "response": Params{"status": "completed", "id": "r", "output": output, "usage": Params{"input_tokens": 8, "output_tokens": 2}}})
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", data)
	}))
	t.Cleanup(server.Close)
	svc := testservice.Start(t, server.URL)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(svc.Home, "cache"))
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	for _, name := range []string{"shared.txt", "left.txt", "right.txt"} {
		if err := os.WriteFile(filepath.Join(svc.Workspace, name), []byte("baseline\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=Fixture", "-c", "user.email=test@example.invalid", "commit", "-qm", "base"}} {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = svc.Workspace
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
	}
	origin, err := DialLocal(ctx, svc.Core, svc.Workspace, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer origin.Close()
	source := origin.Local()
	var checkouts [2]local.Isolation
	var targets [2]*Client
	var reviews [2]map[string]local.FileReview
	for i := range checkouts {
		tree, err := source.CreateIsolation(ctx)
		if err != nil {
			t.Fatal(err)
		}
		checkouts[i] = tree
		c, err := DialLocal(ctx, svc.Core, tree.Tree, "test")
		if err != nil {
			t.Fatal(err)
		}
		targets[i] = c
		defer c.Close()
	}
	var work sync.WaitGroup
	for i, name := range []string{"left", "right"} {
		work.Go(func() {
			c := targets[i]
			var s Session
			if err := c.Call(ctx, "session.create", Params{"interactive": true}, &s); err != nil {
				t.Error(err)
				return
			}
			var r struct{ ExecutionID string }
			if err := c.Call(ctx, "turn.submit", Params{"input": name + "-job", "sessionId": s.ID, "submissionId": ID()}, &r); err != nil {
				t.Error(err)
				return
			}
			if err := c.Call(ctx, "turn.wait", Params{"sessionId": s.ID, "executionId": r.ExecutionID}, nil); err != nil {
				t.Error(err)
				return
			}
			var files Changes
			if err := c.Call(ctx, "turn.changes", Params{"sessionId": s.ID, "executionId": r.ExecutionID}, &files); err != nil || files.ExecutionID != r.ExecutionID || len(files.Files) != 2 || files.Unverified {
				t.Error("incorrect task attribution", err)
			}
		})
	}
	work.Wait()
	if t.Failed() {
		return
	}
	for i, tree := range checkouts {
		items, err := source.IsolationChanges(ctx, tree.ID)
		if err != nil || len(items) != 2 {
			t.Fatal("checkout changes", err, len(items))
		}
		reviews[i] = map[string]local.FileReview{}
		for _, row := range items {
			v, err := source.PreviewIsolation(ctx, tree.ID, row)
			if err != nil || v.Before != "baseline\n" || v.Reason != "" {
				t.Fatal("missing baseline", err)
			}
			reviews[i][row.Path] = v
		}
	}
	if err := source.ApplyIsolation(ctx, checkouts[1].ID, reviews[0]["shared.txt"]); err == nil {
		t.Fatal("accepted cross-checkout review")
	}
	var applied atomic.Int32
	for i, name := range []string{"left", "right"} {
		work.Go(func() {
			if err := source.ApplyIsolation(ctx, checkouts[i].ID, reviews[i][name+".txt"]); err != nil {
				t.Error(err)
			}
			if err := source.ApplyIsolation(ctx, checkouts[i].ID, reviews[i]["shared.txt"]); err == nil {
				applied.Add(1)
			}
		})
	}
	work.Wait()
	if applied.Load() != 1 {
		t.Fatalf("expected one shared publication, got %d", applied.Load())
	}
	read := func(root, name string) string {
		b, err := os.ReadFile(filepath.Join(root, name+".txt"))
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(b))
	}
	winner := read(svc.Workspace, "shared")
	if !slices.Contains([]string{"left", "right"}, winner) {
		t.Fatal("no winner")
	}
	for i, name := range []string{"left", "right"} {
		if read(checkouts[i].Tree, "shared") != name || read(svc.Workspace, name) != name || turns[i].Load() != 2 {
			t.Fatal("lost proposal or disjoint file")
		}
		if name != winner {
			items, err := source.IsolationChanges(ctx, checkouts[i].ID)
			if err != nil || len(items) != 1 || items[0].Kind != "conflict" {
				t.Fatal("missing conflict", err)
			}
			v, err := source.PreviewIsolation(ctx, checkouts[i].ID, items[0])
			if err != nil || v.Before != winner+"\n" || v.After != name+"\n" || v.Reason == "" {
				t.Fatal("incomplete conflict comparison", err)
			}
			if source.ApplyIsolation(ctx, checkouts[i].ID, v) == nil {
				t.Fatal("published conflicting result")
			}
		}
	}
}
