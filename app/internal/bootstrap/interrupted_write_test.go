package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	"github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/tool"
)

type markerWrite struct {
	path  string
	crash bool
}

func (markerWrite) Definition() model.FunctionTool {
	return model.FunctionTool{Name: "append_marker", Description: "Append one test marker.", Parameters: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)}
}
func (m markerWrite) Run(context.Context, json.RawMessage) tool.Result {
	f, err := os.OpenFile(m.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return tool.Result{Err: err}
	}
	_, err = f.WriteString("marker\n")
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return tool.Result{Err: err}
	}
	if m.crash {
		os.Exit(committedExitCode)
	}
	return tool.Result{Output: "done"}
}

// The subprocess exits after the external effect and before Run can return a
// result. A new host must wait for verification, even if the model is online.
func TestProcessExitBetweenWriteAndReceipt(t *testing.T) {
	const key = "LUNE_TEST_WRITE_EXIT_DIR"
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	dir := os.Getenv(key)
	child := dir != ""
	if !child {
		dir = t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "workspace"), 0700); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestProcessExitBetweenWriteAndReceipt$")
		cmd.Env = append(os.Environ(), key+"="+dir)
		out, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != committedExitCode {
			t.Fatalf("child did not stop at the write: %v %.500s", err, out)
		}
	}
	db, err := sqlite.Open(ctx, filepath.Join(dir, "state"), sqlite.Options{Exclusive: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	workspace := filepath.Join(dir, "workspace")
	marker := filepath.Join(workspace, "marker.txt")
	provider := &planRuntimeProvider{responses: []*model.ModelResponse{completedText("verified")}}
	if child {
		provider.responses = []*model.ModelResponse{{Status: "completed", Output: []model.ResponseOutputItem{model.OutputFunctionCall{CallID: "write-once", Name: "append_marker", Arguments: "{}"}}}}
	}
	rt := newPlanCodingRuntime(t, workspace, db.StateDir(), provider, db.Session(), tool.Registration{
		Tool: markerWrite{marker, child}, Metadata: tool.Metadata{Category: tool.Category{Name: "test", Description: "Recovery test"}, PermissionClass: tool.PermissionWorkspaceWrite, AlwaysVisible: true},
	})
	defer rt.Shutdown(context.Background())
	if child {
		id := mustCreatePlanSession(t, rt)
		input, _ := core.NewTaskInput("append")
		_, err := rt.RunTask(ctx, core.TaskRequest{SessionID: id, Input: input})
		t.Fatal("expected process exit", err)
	}
	rows, err := rt.ListSessionTaskSnapshots(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatal("missing work", err)
	}
	id := rows[0].SessionID
	sr, err := rt.OpenSessionRuntime(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	defer sr.Close(context.Background())
	view, err := sr.ControlView(ctx)
	if err != nil || len(view.Pending) != 1 || view.Pending[0].ToolRecovery == nil {
		t.Fatal("no verification request", err, view.State.Task.Status, len(view.Pending))
	}
	req := view.Pending[0].ToolRecovery
	if req.RetryAllowed || req.CallID != "write-once" || len(provider.snapshotRequests()) != 0 {
		t.Fatal("unexpected replay")
	}
	if err = sr.ResolveToolRecovery(ctx, req.InvocationID, core.ToolRecoveryResolution{Decision: core.ToolRecoveryRetry}); !errors.Is(err, core.ErrToolRecoveryRetryNotAllowed) {
		t.Fatal("repeated non-idempotent write", err)
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "marker\n" {
		t.Fatal("original marker missing or duplicated", err)
	}
	if err = sr.ResolveToolRecovery(ctx, req.InvocationID, core.ToolRecoveryResolution{Decision: core.ToolRecoveryResolve, Output: "Verified the marker."}); err != nil {
		t.Fatal(err)
	}
	result, err := rt.ResumeTask(ctx, id)
	if err != nil || result.Status != core.TaskCompleted || len(provider.snapshotRequests()) != 1 {
		t.Fatal(result.Status, err)
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "marker\n" {
		t.Fatal("write repeated after verification", err)
	}
}
