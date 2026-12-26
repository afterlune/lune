package core

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/host/tool"
)

type childResource struct {
	testResources
	id string
}

func (r *childResource) RequireIdle(_ context.Context, id string) error {
	if r.id == id {
		return errResourceBusy
	}
	return nil
}

func TestDeleteSessionTreeRollback(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	p := &scriptedHostProvider{responses: []*model.ModelResponse{askUserToolCallResponse("wait", []string{"yes"})}}
	cfg := testProtocolConfig(runtimeTestConfig(t.TempDir(), t.TempDir(), p))
	db, err := sqlite.Open(ctx, cfg.StateDir, sqlite.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg.SessionStore, cfg.LeaseGuard = db.Session(), db
	cfg.Tools = []tool.Registration{pauseToolRegistration()}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	s, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	task, err := c.RunTask(ctx, TaskRequest{SessionID: s.ID, Input: mustSettingsTaskInput(t, "preserve this")})
	if task.Status != TaskPaused {
		t.Fatal(task.Status, err)
	}
	link := delegation{SessionID: "child", ExecutionID: "worker", ParentSessionID: s.ID, ParentExecutionID: task.ExecutionID, InvocationID: "job"}
	if _, err := c.createLinkedSession(ctx, nil, s.Settings, &link); err != nil {
		t.Fatal(err)
	}
	createBareTestCheckpoint(t, c, storage.SessionRunID(link.SessionID))
	doc, _ := json.Marshal(map[string]delegation{"job": link})
	if _, _, err = c.documents.MutateDocument(ctx, s.ID, storage.ChildrenNamespace, storage.ActiveChildren, "", func(*storage.Document) (*storage.Document, error) {
		return &storage.Document{Data: doc}, nil
	}, nil); err != nil {
		t.Fatal(err)
	}
	busy := &childResource{id: link.SessionID}
	c.resources = []SessionResources{busy}
	if err := c.DeleteSession(ctx, s.ID); !errors.Is(err, errResourceBusy) || busy.stopped != 0 {
		t.Fatal(err, busy.stopped)
	}
	busy.id = ""
	if _, err = db.DB().ExecContext(ctx, `CREATE TRIGGER reject_delete BEFORE DELETE ON sessions WHEN OLD.id!='child' BEGIN SELECT RAISE(ABORT,'delete fault'); END`); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteSession(ctx, s.ID); err == nil {
		t.Fatal("fault not injected")
	}
	check := func(id string) {
		t.Helper()
		if _, err := c.sessionHeader(ctx, id); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := c.pendingState(ctx, id); !ok || err != nil {
			t.Fatal("lost checkpoint", id, err)
		}
	}
	check(s.ID)
	check(link.SessionID)
	if waits, err := c.PendingExternalWaits(ctx, s.ID); err != nil || len(waits) != 1 {
		t.Fatal("lost wait", err)
	}
	if rows, err := c.QueuedTurns(ctx, s.ID); err != nil || len(rows) != 1 || rows[0].Status != storage.QueuedTurnPaused {
		t.Fatal("lost queue", err)
	}
	if _, err = db.DB().ExecContext(ctx, "DROP TRIGGER reject_delete"); err != nil {
		t.Fatal(err)
	}
	if err = c.DeleteSession(ctx, s.ID); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{s.ID, link.SessionID} {
		if _, err := c.sessionHeader(ctx, id); !errors.Is(err, storage.ErrNotFound) {
			t.Fatal("session not removed", err)
		}
		if _, err := db.Session().LoadCheckpoint(ctx, storage.SessionRunID(id)); !errors.Is(err, storage.ErrCheckpointNotFound) {
			t.Fatal("checkpoint not removed", err)
		}
	}
	var blocks int
	if err := db.DB().QueryRowContext(ctx, "SELECT count(*) FROM history_blocks").Scan(&blocks); err != nil || blocks != 0 {
		t.Fatal("orphan history", blocks, err)
	}
}
