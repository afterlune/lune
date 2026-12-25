package core

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/afterlune/lune"
	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/tools"
)

func TestFileObservationRestart(t *testing.T) {
	for _, mode := range []string{"resume", "fork", "conflict", "substituted", "net", "mixed", "revert", "fork-edit"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			provider := &scriptedHostProvider{responses: []*model.ModelResponse{
				hostToolCallResponse("read", "read_file", `{"path":"sample"}`),
				askUserToolCallResponse("Continue?", []string{"yes"}),
				hostToolCallResponse("write", "write_file", `{"path":"sample","content":"changed"}`),
				hostTextResponse("finished"),
			}}
			edits := mode == "net" || mode == "mixed" || mode == "revert" || mode == "fork-edit"
			if edits {
				provider.responses[0] = hostToolCallResponse("first", "edit_file", `{"path":"sample","edits":[{"old_text":"original","new_text":"intermediate"}]}`)
				next := "final"
				if mode == "revert" {
					next = "original"
				}
				provider.responses[2] = hostToolCallResponse("last", "edit_file", `{"path":"sample","edits":[{"old_text":"intermediate","new_text":"`+next+`"}]}`)
			}
			cfg := runtimeTestConfig(t.TempDir(), t.TempDir(), provider)
			path := filepath.Join(cfg.Workspace, "sample")
			must(os.WriteFile(path, []byte("original"), 0600))
			set, err := tools.NewToolset(tools.ToolsetOptions{Workspace: cfg.Workspace, StateDir: cfg.StateDir})
			must(err)
			defer set.Close(context.Background())
			cfg.Tools = append(set.Registrations(), pauseToolRegistration())
			cfg.PermissionPolicy = set.PermissionPolicy(nil)
			if mode == "substituted" {
				cfg.ToolInterceptors = []tool.Interceptor{func(ctx context.Context, inv tool.ToolInvocation, next tool.ToolInvoker) tool.Result {
					result := next(ctx, inv)
					if inv.Name == "read_file" {
						result.Output = "omitted"
					}
					return result
				}}
			}
			open := func() (*Core, func()) {
				db, err := sqlite.Open(ctx, cfg.StateDir, sqlite.Options{})
				must(err)
				cfg.SessionStore, cfg.LeaseGuard = db.Session(), db
				c, err := New(cfg)
				must(err)
				return c, func() { must(c.Close(context.Background())); must(db.Close()) }
			}
			c, closeCore := open()
			saved, err := c.CreateSession(ctx, nil)
			must(err)
			must(c.SetSessionSettings(ctx, saved.ID, SessionSettings{PermissionMode: string(PermissionWorkspace)}))
			rt, err := c.OpenSessionRuntime(ctx, saved.ID)
			must(err)
			sub, err := rt.SubmitTurn(ctx, TurnRequest{Input: mustSettingsTaskInput(t, "work")}, StartIfIdle)
			must(err)
			result, err := rt.WaitTurn(ctx, sub.ExecutionID)
			must(err)
			if result.Status != TaskPaused {
				t.Fatal(result.Status)
			}
			must(rt.Close(ctx))
			closeCore()
			c, closeCore = open()
			defer closeCore()
			want := "original"
			switch mode {
			case "resume":
				want = "changed"
			case "net":
				want = "final"
			case "mixed":
				want = "user final"
				must(os.WriteFile(path, []byte("user intermediate"), 0600))
			case "fork", "fork-edit":
				if edits {
					want = "final"
				}
				saved, err = c.ForkPausedTask(ctx, saved.ID)
				must(err)
			case "conflict":
				want = "external"
				must(os.WriteFile(path, []byte(want), 0600))
			}
			rt, err = c.OpenSessionRuntime(ctx, saved.ID)
			must(err)
			defer rt.Close(ctx)
			requests, err := rt.PendingRequests(ctx)
			must(err)
			if len(requests) != 1 || requests[0].ExternalWait == nil {
				t.Fatal("expected one external wait")
			}
			wait := requests[0].ExternalWait
			must(rt.CompleteExternalWaitWithPermissionLimit(ctx, wait.ID, ExternalWaitResult{Output: "yes"}, PermissionWorkspace))
			result, err = rt.WaitTurn(ctx, wait.ExecutionID)
			must(err)
			if result.Status != TaskCompleted {
				t.Fatal(result.Status)
			}
			got, err := os.ReadFile(path)
			must(err)
			if string(got) != want {
				t.Fatalf("got %q, want %q", got, want)
			}
			page, err := c.TaskChanges(ctx, saved.ID, wait.ExecutionID, "", 1)
			must(err)
			if page.Unverified {
				t.Fatal("unverified write")
			}
			switch mode {
			case "resume", "net", "fork-edit":
				initial := "original"
				if mode == "fork-edit" {
					initial = "intermediate"
				}
				if len(page.Files) != 1 {
					t.Fatal("missing change")
				}
				f := page.Files[0]
				if f.Path != "sample" || f.Kind != "modified" || len(f.Lines) != 2 || f.Lines[0].Text != initial || f.Lines[1].Text != want {
					t.Fatal("incorrect net diff", f)
				}
			case "mixed":
				if len(page.Files) != 1 || page.Files[0].Kind != "mixed" || len(page.Files[0].Lines) != 0 {
					t.Fatal("external change attributed")
				}
			default:
				if len(page.Files) != 0 {
					t.Fatal("expected no changes")
				}
			}
			for _, request := range provider.seenRequests {
				for _, item := range request.Input.Items {
					if f, ok := item.(model.InputFunctionCallOutput); ok && f.Private.Key != "" {
						t.Fatal("private observation leaked to provider")
					}
				}
			}
		})
	}
}

func TestPrivateReceiptWireIsolation(t *testing.T) {
	output := model.InputFunctionCallOutput{CallID: "id", Output: model.NewToolOutputText("visible"), Private: lune.PrivateReceipt{Key: "private-key", Value: "private-value"}}
	data, err := encodeToolCallOutput(output)
	if err != nil {
		t.Fatal(err)
	}
	recovered, _, err := decodeStoredToolCall(data)
	if err != nil || recovered.Private != output.Private {
		t.Fatal("lost observation", err)
	}
	wire, err := json.Marshal(recovered)
	if err != nil || strings.Contains(string(wire), "private") {
		t.Fatal("private receipt on wire", err)
	}
}
