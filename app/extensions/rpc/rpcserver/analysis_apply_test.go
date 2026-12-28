package rpcserver

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/app/extensions/workflow/analysis"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/ext"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/host/storage/memory"
)

func TestAnalysisApply(t *testing.T) {
	for _, scenario := range []string{"review", "diagnosis", "stale", "dispatch", "busy", "deleted", "draft"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			workspace := t.TempDir()
			if err := exec.Command("git", "init", "-q", workspace).Run(); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(workspace, "file")
			if err := os.WriteFile(path, []byte("before"), 0600); err != nil {
				t.Fatal(err)
			}
			provider := &scriptedRPCProvider{responses: []*model.ModelResponse{rpcTextResponseWithText("ORIGINAL REPORT"), rpcTextResponseWithText("FOLLOWUP"), rpcTextResponseWithText("finished")}}
			cfg := workspaceFixtureConfig(provider)
			cfg.Workspace = workspace
			store := memory.NewSessionStore()
			cfg.SessionStore = store
			guard := analysis.Scope(workspace, nil)
			if scenario == "dispatch" {
				check := guard.Check
				guard.Check = func(ctx context.Context, id string, data json.RawMessage) error {
					if err := os.WriteFile(path, []byte("after"), 0600); err != nil {
						return err
					}
					return check(ctx, id, data)
				}
			}
			cfg.TurnScopes = []ext.TurnScope{guard}
			client, err := core.New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Shutdown(context.Background())
			source, err := client.CreateSessionWithSettings(ctx, nil, core.SessionSettings{PermissionMode: string(core.PermissionFullAccess)})
			if err != nil {
				t.Fatal(err)
			}
			srv, err := NewWithOptions(client, rand.Text(), ServerOptions{MaxPermissionMode: core.PermissionReadOnly})
			if err != nil {
				t.Fatal(err)
			}
			conn := connection{server: srv, ctx: ctx}
			req := analysis.Request{Kind: "review", SubmissionID: "start", SourceSessionID: source.ID}
			if scenario == "draft" {
				req.SourceSessionID = ""
			}
			if scenario == "diagnosis" {
				req.Kind = "diagnosis"
			}
			svc := conn.analysisService()
			target, err := svc.Start(ctx, req)
			if err != nil || target.ID == "" {
				t.Fatal(err)
			}
			sr, err := client.OpenSessionRuntime(ctx, target.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer sr.Close(context.Background())
			if res, err := sr.WaitTurn(ctx, target.Analysis.ExecutionID); err != nil || res.Status != core.TaskCompleted {
				t.Fatal(res.Status, err)
			}
			input, _ := core.NewTaskInput("discuss")
			sub, err := sr.SubmitTurn(ctx, core.TurnRequest{Input: input, PermissionMode: core.PermissionFullAccess}, core.StartIfIdle)
			if err != nil || sub.PermissionMode != core.PermissionReadOnly {
				t.Fatal("follow-up permission", sub.PermissionMode, err)
			}
			if res, err := sr.WaitTurn(ctx, sub.ExecutionID); err != nil || res.Status != core.TaskCompleted {
				t.Fatal(res.Status, err)
			}
			if scenario == "stale" {
				if err := os.WriteFile(path, []byte("changed"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "busy" {
				if _, _, err := store.EnqueueTurn(ctx, storage.QueuedTurn{SessionID: source.ID, QueueID: "existing", ExecutionID: "existing", Request: json.RawMessage("{}")}, json.RawMessage("{}")); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "deleted" {
				if err := client.DeleteSession(ctx, source.ID); err != nil {
					t.Fatal(err)
				}
			}
			params, _ := json.Marshal(map[string]string{"sessionId": target.ID, "submissionId": "send"})
			got, rpcErr := conn.dispatch("analysis.apply", params)
			switch scenario {
			case "stale", "draft", "busy", "deleted":
				if rpcErr == nil {
					t.Fatal("unsafe handoff accepted")
				}
				if scenario != "deleted" {
					rows, err := client.QueuedTurns(ctx, source.ID)
					if err != nil || len(rows) != 0 && scenario != "busy" || scenario == "busy" && len(rows) != 1 {
						t.Fatal("unexpected work", err)
					}
				}
				return
			}
			if rpcErr != nil {
				t.Fatal(rpcErr)
			}
			accepted := got.(core.TurnSubmission)
			if accepted.PermissionMode != core.PermissionReadOnly || accepted.SessionID != source.ID {
				t.Fatal("wrong destination or permission", accepted)
			}
			rt, err := client.OpenSessionRuntime(ctx, source.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Close(context.Background())
			res, err := rt.WaitTurn(ctx, accepted.ExecutionID)
			if err != nil {
				t.Fatal(err)
			}
			again, err := svc.Apply(ctx, target.ID, "send")
			if err != nil || again != accepted {
				t.Fatal("lost original receipt", err)
			}
			provider.mu.Lock()
			defer provider.mu.Unlock()
			if scenario == "dispatch" {
				if len(provider.requests) != 2 || res.Status != core.TaskFailed {
					t.Fatal("stale dispatch", len(provider.requests), res.Status)
				}
				return
			}
			if len(provider.requests) != 3 || res.Status != core.TaskCompleted {
				t.Fatal("unexpected requests", len(provider.requests), res.Status)
			}
			data, _ := json.Marshal(provider.requests[2].Input)
			if !strings.Contains(string(data), "ORIGINAL REPORT") || strings.Contains(string(data), "FOLLOWUP") {
				t.Fatal("wrong report sent")
			}
		})
	}
}
