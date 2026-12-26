package core

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	m "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/tools"
)

func TestFileObservationRepeatedCallID(t *testing.T) {
	for _, id := range []string{"unique", "same"} {
		t.Run(id, func(t *testing.T) {
			ctx := t.Context()
			p := &scriptedHostProvider{responses: []*m.ModelResponse{
				hostToolCallResponse("same", "read_file", `{"path":"old"}`),
				hostTextResponse("complete"),
				hostToolCallResponse(id, "read_file", `{"path":"next"}`),
				hostToolCallResponse("write", "write_file", `{"path":"next","content":"updated"}`),
				hostTextResponse("complete"),
			}}
			cfg := runtimeTestConfig(t.TempDir(), t.TempDir(), p)
			for _, f := range []string{"old", "next"} {
				if e := os.WriteFile(filepath.Join(cfg.Workspace, f), []byte(f), 0600); e != nil {
					t.Fatal(e)
				}
			}
			set, e := tools.NewToolset(tools.ToolsetOptions{Workspace: cfg.Workspace, StateDir: cfg.StateDir})
			if e != nil {
				t.Fatal(e)
			}
			defer set.Close(context.Background())
			cfg.Tools = set.Registrations()
			cfg.PermissionPolicy = set.PermissionPolicy(nil)
			db, e := sqlite.Open(ctx, cfg.StateDir, sqlite.Options{})
			if e != nil {
				t.Fatal(e)
			}
			defer db.Close()
			cfg.SessionStore = db.Session()
			cfg.LeaseGuard = db
			c, e := New(cfg)
			if e != nil {
				t.Fatal(e)
			}
			defer c.Close(context.Background())
			if e = c.SetPermissionMode(PermissionWorkspace); e != nil {
				t.Fatal(e)
			}
			s, e := c.CreateSession(ctx, nil)
			if e != nil {
				t.Fatal(e)
			}
			for _, txt := range []string{"inspect a file", "inspect another file and replace it"} {
				result, e := c.RunTask(ctx, TaskRequest{SessionID: s.ID, Input: mustSettingsTaskInput(t, txt)})
				if e != nil || result.Status != TaskCompleted {
					t.Fatal(e, result.Status)
				}
			}
			b, e := os.ReadFile(filepath.Join(cfg.Workspace, "next"))
			if e != nil {
				t.Fatal(e)
			}
			req, _ := json.Marshal(p.seenRequests[len(p.seenRequests)-1].Input)
			t.Logf("result %q, missing read? %t", b, bytes.Contains(req, []byte("cannot overwrite without")))
			if string(b) != "updated" {
				t.Error("a stale output consumed the new receipt")
			}
		})
	}
}
