package workbench

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync/atomic"
	"time"

	"context"
	"errors"
	"github.com/afterlune/lune/app/local"
	"github.com/afterlune/lune/desktop/internal/testservice"
	"testing"

	"github.com/afterlune/lune/desktop/internal/client"
)

type savedSelection struct {
	session client.Session
	calls   int
}

func (s *savedSelection) Call(_ context.Context, method string, params, out any) error {
	s.calls++
	if method != "session.get" || params.(client.Params)["sessionId"] != s.session.ID {
		return errors.New("unexpected lookup")
	}
	*out.(*client.Session) = s.session
	return nil
}

func TestRestoreSelectionBeyondFirstPage(t *testing.T) {
	last := &savedSelection{session: client.Session{ID: "old"}}
	first := []client.Session{{ID: "recent"}}
	current, items := restoreSelection(t.Context(), last, first, "old", false)
	if current != "old" || len(items) != 2 || items[0].ID != "old" || last.calls != 1 {
		t.Fatalf("did not restore %q", current)
	}
	current, items = restoreSelection(t.Context(), last, first, "recent", false)
	if current != "recent" || len(items) != 1 || last.calls != 1 {
		t.Fatal("unnecessary lookup")
	}
	last.session.Archived = true
	current, _ = restoreSelection(t.Context(), last, first, "old", false)
	if current != "recent" {
		t.Fatal("archived session was restored")
	}
	current, _ = restoreSelection(t.Context(), last, first, "old", true)
	if current != "old" {
		t.Fatal("explicit archived selection was lost")
	}
	current, _ = restoreSelection(t.Context(), last, first, "deleted", false)
	if current != "recent" {
		t.Fatal("unavailable session took over")
	}
}

func TestSavedSessionRestoresWithoutSidebarIndex(t *testing.T) {
	svc := testservice.Start(t, "http://127.0.0.1:1")
	c, err := client.DialLocal(t.Context(), svc.Core, svc.Workspace, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var sessions [2]client.Session
	for i := range sessions {
		if err := c.Call(t.Context(), "session.create", client.Params{"interactive": true}, &sessions[i]); err != nil {
			t.Fatal(err)
		}
	}
	var items []client.Session
	if err := c.Call(t.Context(), "session.list", client.Params{"limit": 100}, &items); err != nil || len(items) != 2 {
		t.Fatal("list", err)
	}
	wanted := items[1].ID
	if err := svc.Core.Request(t.Context(), "workspaces/active-session", client.Params{"path": svc.Workspace, "sessionId": wanted}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Detach(t.Context()); err != nil {
		t.Fatal(err)
	}

	// A malformed timestamp in another project must not make us fall back
	// to the newest session and restore the wrong editor.
	db, err := sql.Open("sqlite", filepath.Join(svc.Home, ".lune", "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("INSERT INTO workspaces (id,path,name,created_at,updated_at,last_opened_at) VALUES ('other',?,'other',0,0,'invalid')", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	win, tt := testerWindow(t, svc)
	waitUI(t, win, tt, func() bool { return win.canSubmit() && win.nav.indexProblem.Peek() != "" })
	if win.selected.Peek() != wanted {
		t.Fatalf("wrong session with unavailable index: %s", win.selected.Peek())
	}
}

func TestExactTurnAcrossSameTitleWorkspaces(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(calls.Add(1))
		messageReply(w, i, fmt.Sprint("answer-", i))
	}))
	t.Cleanup(server.Close)
	other := t.TempDir()
	svc := testservice.Start(t, server.URL)
	w, tt := testerWindow(t, svc)
	waitUI(t, w, tt, w.canSubmit)
	send := func(text string) string {
		t.Helper()
		w.input.Set(text)
		old := calls.Load()
		w.send()
		waitUI(t, w, tt, func() bool {
			return w.canSubmit() && !w.busy() && calls.Load() > old && w.view.Peek() != nil && w.view.Peek().LastResult.Status == "completed" && slices.ContainsFunc(w.rows.Peek(), func(m *message) bool { return m.text != nil && m.text.Peek() == fmt.Sprint("answer-", old+1) })
		})
		return w.view.Peek().LastResult.ExecutionID
	}
	first := send("same title")
	id := w.selected.Peek()
	original := w.rows.Peek()[0].key
	send("needle in the middle")
	middle := w.rows.Peek()[2].key
	send("last task")
	w.open(other)
	waitUI(t, w, tt, w.canSubmit)
	send("same title")
	w.input.Set("keep this text")
	w.visitTask(local.Task{SessionID: id, ExecutionID: first, Workspace: svc.Workspace}, "")
	waitUI(t, w, tt, func() bool { return w.canSubmit() && w.view.Peek() != nil && w.selected.Peek() == id })
	if w.reading.match.Peek() != original || w.input.Peek() != "" {
		t.Fatal("wrong turn on notification")
	}
	w.studio.Collapsed[svc.Workspace] = true
	w.reviseLayout()
	w.nav.searching.Set(true)
	w.nav.query.Set("not present")
	w.search()
	w.nav.query.Set("needle")
	w.search()
	waitUI(t, w, tt, func() bool { return !w.nav.loading.Peek() && len(w.sessions.Peek()) == 1 })
	if err := tt.Click("same title"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if w.reading.match.Peek() != middle {
		t.Fatal("search did not reveal matching message")
	}
	w.nav.query.Set("not present")
	w.list(false)
	waitUI(t, w, tt, func() bool { return !w.nav.loading.Peek() && slices.Contains(tt.Texts(), "No matching sessions") })
	w.nav.query.Set("")
	w.list(false)
	waitUI(t, w, tt, func() bool { return !w.nav.loading.Peek() && len(w.sessions.Peek()) == 1 })
	tt.Advance(time.Second)
	if !w.studio.Collapsed[svc.Workspace] || w.selected.Peek() != id || w.reading.match.Peek() != middle {
		t.Fatal("clearing search changed navigation")
	}
	w.open(other)
	waitUI(t, w, tt, w.canSubmit)
	if w.input.Peek() != "keep this text" || calls.Load() != 4 {
		t.Fatal("lost other draft or resent work")
	}
}
