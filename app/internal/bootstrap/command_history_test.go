package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afterlune/lune/app/adapters/storage/sqlite/session"
	"github.com/afterlune/lune/app/extensions/mcp"
	"github.com/afterlune/lune/app/extensions/workflow/analysis"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/host/storage/memory"
	"github.com/afterlune/lune/app/internal/host/tool"
)

type historyExecutor struct{ runs atomic.Int32 }

func (e *historyExecutor) Execute(_ context.Context, req tool.CommandRequest) (tool.CommandResult, error) {
	e.runs.Add(1)
	return tool.CommandResult{ExitCode: new(7), Output: "START" + strings.Repeat("x", 6000) + "HIDDEN" + strings.Repeat("y", 85000) + "LAST"}, nil
}

// Exercise real category discovery, the authorization and invocation paths,
// and committed session history. Never use a model-provided call ID as proof.
func TestCommandHistoryReadAuthority(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			dir, state := t.TempDir(), t.TempDir()
			project, _ := testProjectWithProvider()
			p, executor := &queuedToolProvider{}, &historyExecutor{}
			var sqliteStore *session.Store
			open := func() *Runtime {
				t.Helper()
				var db core.SessionStore = memory.NewSessionStore()
				if backend == "sqlite" {
					s, err := session.Open(filepath.Join(state, "history.db"))
					if err != nil {
						t.Fatal(err)
					}
					sqliteStore = s
					t.Cleanup(func() { _ = s.Close() })
					db = s
				}
				r, err := New(Config{Config: core.Config{Workspace: dir, StateDir: state, ProjectConfig: &project,
					ModelProviders: map[string]model.Provider{"stub": p}, SessionStore: db, CommandExecutor: executor},
					Memory: mcp.MemoryConfig{Disabled: true}})
				if err != nil {
					t.Fatal(err)
				}
				if err := r.SetPermissionMode(core.PermissionFullAccess); err != nil {
					t.Fatal(err)
				}
				return r
			}
			rt := open()
			defer func() { _ = rt.Close(context.Background()) }()
			id := mustCreatePlanSession(t, rt)
			if err := rt.SetSessionPermissionMode(ctx, id, core.PermissionFullAccess); err != nil {
				t.Fatal(err)
			}
			turn := 0
			run := func(sid string, limit core.PermissionMode, name, args string) string {
				t.Helper()
				turn++
				cid := fmt.Sprintf("call-%d", turn)
				p.mu.Lock()
				p.toolOutputs = nil
				p.steps = nil
				if name != "command" {
					p.steps = append(p.steps, model.OutputFunctionCall{CallID: "select-" + cid, Name: "select_tool_category", Arguments: fmt.Sprintf(`{"category":"command","tools":[%q]}`, name)})
				}
				p.steps = append(p.steps, model.OutputFunctionCall{CallID: cid, Name: name, Arguments: args})
				p.mu.Unlock()
				prompt := "inspect the build"
				if name == "command" {
					// Push the first turn outside the working tail.
					prompt += strings.Repeat(" build context", 1400)
				}
				input, _ := core.NewTaskInput(prompt)
				res, err := rt.RunTask(ctx, core.TaskRequest{SessionID: sid, PermissionLimit: limit, Input: input})
				if err != nil || res.Status != core.TaskCompleted {
					t.Fatalf("turn %d: %s %v", turn, res.Status, err)
				}
				p.mu.Lock()
				defer p.mu.Unlock()
				for _, out := range p.toolOutputs {
					if text, ok := strings.CutPrefix(out, cid+":"); ok {
						return text
					}
				}
				t.Fatalf("turn %d has no result for %s", turn, name)
				return ""
			}
			first := run(id, "", "command", `{"command":"build"}`)
			var preview tool.CommandOutput
			if json.Unmarshal([]byte(first), &preview) != nil || preview.Command.ID == "" || len(first) > 8192 ||
				!strings.HasPrefix(preview.Output, "START") || !strings.HasSuffix(preview.Output, "LAST") || strings.Contains(first, "HIDDEN") {
				t.Fatalf("bad command preview: %d bytes %q", len(first), first[:min(130, len(first))])
			}
			// Drop the ID from the model context. Keep the actual committed
			// origin, then force discovery through the model's deferred tool.
			follow, _ := core.NewTaskInput("end the inspection")
			if _, err := rt.RunTask(ctx, core.TaskRequest{SessionID: id, Input: follow}); err != nil {
				t.Fatal(err)
			}
			compacted, err := rt.Compact(ctx, id)
			if err != nil || !compacted.Compacted {
				t.Fatalf("compaction failed: %v", err)
			}
			after, err := json.Marshal(compacted.Items)
			if err != nil || strings.Contains(string(after), preview.Command.ID) {
				t.Fatal("the fixture must lose the command ID during compaction")
			}
			if backend == "sqlite" {
				if err := rt.Close(ctx); err != nil {
					t.Fatal(err)
				}
				if err := sqliteStore.Close(); err != nil {
					t.Fatal(err)
				}
				rt = open()
			}
			discover := func(sid string, ceiling core.PermissionMode, want bool) string {
				t.Helper()
				body := run(sid, ceiling, "command_status", "{}")
				if !want {
					if strings.Contains(body, preview.Command.ID) || strings.Contains(body, "build") {
						t.Fatal("reference escaped its scope", turn)
					}
					return ""
				}
				var refs struct {
					Commands []struct {
						ID      string `json:"command_id"`
						Command string `json:"command"`
					} `json:"commands"`
				}
				if json.Unmarshal([]byte(body), &refs) != nil || len(refs.Commands) != 1 || refs.Commands[0].Command != "build" || refs.Commands[0].ID != preview.Command.ID || strings.Contains(body, "START") || strings.Contains(body, "binding") {
					t.Fatalf("discovery failed: %.240s", body)
				}
				return refs.Commands[0].ID
			}
			handle := discover(id, "", true)
			findArgs := fmt.Sprintf(`{"command_id":%q,"find":"HID"}`, handle)
			find := func(sid string, ceiling core.PermissionMode, want bool) {
				t.Helper()
				body := run(sid, ceiling, "command_status", findArgs)
				var result tool.CommandOutput
				ok := json.Unmarshal([]byte(body), &result) == nil && result.Search != nil && result.Search.Match != nil
				if want {
					if !ok || result.Search.Match.From != 6005 || !strings.Contains(result.Output, "HIDDEN") || result.Command.ID != handle || len(body) > 8192 {
						t.Fatalf("lost command after summary, turn %d: %.160s", turn, body)
					}
				} else if ok || strings.Contains(body, "HIDDEN") || strings.Contains(body, "START") {
					t.Fatal("search escaped its scope", turn)
				}
			}
			find(id, "", true)
			args := fmt.Sprintf(`{"command_id":%q,"cursor":6005,"limit_bytes":6}`, handle)
			read := func(owner string, ceiling core.PermissionMode, want bool) {
				t.Helper()
				body := run(owner, ceiling, "command_status", args)
				var page tool.CommandOutput
				if want {
					if json.Unmarshal([]byte(body), &page) != nil || page.Output != "HIDDEN" || page.Cursor != 6005 || page.NextCursor != 6011 ||
						page.Command.ID != handle || page.Command.ExitCode == nil || *page.Command.ExitCode != 7 {
						t.Fatalf("missing authorized range in turn %d: %.180s", turn, body)
					}
				} else if strings.Contains(body, "HIDDEN") || strings.Contains(body, "START") || strings.Contains(body, "LAST") || json.Unmarshal([]byte(body), &page) == nil && page.Command.ID != "" {
					t.Fatalf("history escaped in turn %d", turn)
				}
			}
			read(id, "", true)
			read(id, core.PermissionWorkspace, false)
			discover(id, core.PermissionWorkspace, false)
			find(id, core.PermissionWorkspace, false)
			if body := run(id, "", "command_stop", fmt.Sprintf(`{"command_id":%q}`, handle)); !strings.Contains(body, "does not belong") {
				t.Fatalf("read permission authorized control: %.180s", body)
			}
			fork, err := rt.ForkSession(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			read(fork.ID, "", false)
			discover(fork.ID, "", false)
			find(fork.ID, "", false)
			original := project.Models.Providers["stub"]
			changed := original
			changed.BaseURL = "https://other-service.invalid"
			project.Models.Providers["stub"] = changed
			if _, err := rt.ReloadProjectConfig(ctx, project, ""); err != nil {
				t.Fatal(err)
			}
			read(id, "", false)
			discover(id, "", false)
			find(id, "", false)
			project.Models.Providers["stub"] = original
			if _, err := rt.ReloadProjectConfig(ctx, project, ""); err != nil {
				t.Fatal(err)
			}
			read(id, "", true)
			discover(id, "", true)
			find(id, "", true)
			if err := rt.SetSessionHistory(ctx, id, json.RawMessage("[]")); err != nil {
				t.Fatal(err)
			}
			read(id, "", false)
			discover(id, "", false)
			find(id, "", false)
			if executor.runs.Load() != 1 {
				t.Fatal("history read relaunched command")
			}
		})
	}
}

// A per-tool budget is insufficient if the host also appends the full text
// as a second message. Check the request assembled after three long failures.
func TestLongCommandRequestBudget(t *testing.T) {
	ctx := t.Context()
	provider := &planRuntimeProvider{}
	for i := 1; i <= 3; i++ {
		call := model.OutputFunctionCall{CallID: fmt.Sprint(i), Name: "command", Arguments: fmt.Sprintf(`{"command":"build %d"}`, i)}
		provider.responses = append(provider.responses, &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{call}})
	}
	provider.responses = append(provider.responses, completedText("done"))
	project, _ := testProjectWithProvider()
	executor := &historyExecutor{}
	rt, err := New(Config{Config: core.Config{
		Workspace: t.TempDir(), StateDir: t.TempDir(), ProjectConfig: &project, ModelProviders: map[string]model.Provider{"stub": provider},
		SessionStore: memory.NewSessionStore(), CommandExecutor: executor,
	}, Memory: mcp.MemoryConfig{Disabled: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(context.Background())
	if err := rt.SetPermissionMode(core.PermissionFullAccess); err != nil {
		t.Fatal(err)
	}
	sid := mustCreatePlanSession(t, rt)
	input, _ := core.NewTaskInput("check the builds")
	res, err := rt.RunTask(ctx, core.TaskRequest{SessionID: sid, Input: input})
	reqs := provider.snapshotRequests()
	if err != nil || res.Status != core.TaskCompleted || len(reqs) != 4 || executor.runs.Load() != 3 {
		t.Fatalf("turn=%s requests=%d runs=%d err=%v", res.Status, len(reqs), executor.runs.Load(), err)
	}
	final, err := json.Marshal(reqs[3])
	if err != nil || len(final) > 36<<10 || strings.Contains(string(final), "HIDDEN") {
		t.Fatalf("final request: %d bytes, err=%v", len(final), err)
	}
	var results int
	for _, item := range reqs[3].Input.Items {
		if result, ok := item.(model.InputFunctionCallOutput); ok {
			results++
			var page tool.CommandOutput
			if result.Output.Text == nil || len(*result.Output.Text) > 8192 || json.Unmarshal([]byte(*result.Output.Text), &page) != nil ||
				!strings.HasPrefix(page.Output, "START") || !strings.HasSuffix(page.Output, "LAST") || page.Command.ExitCode == nil || *page.Command.ExitCode != 7 {
				t.Fatal("missing command evidence", result.CallID)
			}
		}
	}
	if results != 3 {
		t.Fatal("incomplete turn", results)
	}
}

// A resumed task keeps its execution ID, but the client answering a wait
// can narrow the ceiling. Both discovery and a known handle must honor it.
func TestCommandLogResumeCeiling(t *testing.T) {
	for _, ceiling := range []core.PermissionMode{core.PermissionFullAccess, core.PermissionWorkspace} {
		t.Run(string(ceiling), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			p := &queuedToolProvider{steps: []model.OutputFunctionCall{
				{CallID: "start", Name: "command", Arguments: `{"command":"build"}`},
				{CallID: "pause", Name: "plan_pause", Arguments: `{}`},
			}}
			project, _ := testProjectWithProvider()
			executor := &historyExecutor{}
			rt, err := New(Config{Config: core.Config{
				Workspace: t.TempDir(), StateDir: t.TempDir(), ProjectConfig: &project, ModelProviders: map[string]model.Provider{"stub": p},
				SessionStore: memory.NewSessionStore(), CommandExecutor: executor, Tools: []tool.Registration{planPauseRegistration()},
			}, Memory: mcp.MemoryConfig{Disabled: true}})
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Close(context.Background())
			sid := mustCreatePlanSession(t, rt)
			if err = rt.SetSessionPermissionMode(ctx, sid, core.PermissionFullAccess); err != nil {
				t.Fatal(err)
			}
			input, _ := core.NewTaskInput("inspect the build")
			paused, err := rt.RunTask(ctx, core.TaskRequest{SessionID: sid, Input: input})
			if !errors.Is(err, core.ErrTaskPaused) || paused.Status != core.TaskPaused {
				t.Fatalf("pause: %s %v", paused.Status, err)
			}
			commands, err := rt.ListCommands(ctx, sid)
			if err != nil || len(commands) != 1 {
				t.Fatal("expected one command", err)
			}
			id := commands[0].ID
			p.mu.Lock()
			p.steps = []model.OutputFunctionCall{
				{CallID: "select", Name: "select_tool_category", Arguments: `{"category":"command","tools":["command_status"]}`},
				{CallID: "refs", Name: "command_status", Arguments: `{}`},
				{CallID: "find", Name: "command_status", Arguments: fmt.Sprintf(`{"command_id":%q,"find":"HID"}`, id)},
			}
			p.mu.Unlock()
			session, err := rt.OpenSessionRuntime(ctx, sid)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close(context.Background())
			waits, err := rt.PendingExternalWaits(ctx, sid)
			if err != nil || len(waits) != 1 {
				t.Fatal("missing wait", err)
			}
			if err = session.CompleteExternalWaitWithPermissionLimit(ctx, waits[0].ID, core.ExternalWaitResult{Output: "continue"}, ceiling); err != nil {
				t.Fatal(err)
			}
			done, err := session.WaitTurn(ctx, waits[0].ExecutionID)
			if err != nil || done.Status != core.TaskCompleted {
				t.Fatal(done.Status, err)
			}
			p.mu.Lock()
			defer p.mu.Unlock()
			results := map[string]string{}
			for _, s := range p.toolOutputs {
				name, body, _ := strings.Cut(s, ":")
				results[name] = body
			}
			want := ceiling == core.PermissionFullAccess
			if results["refs"] == "" || results["find"] == "" || strings.Contains(results["refs"], id) != want ||
				strings.Contains(results["find"], "HIDDEN") != want || executor.runs.Load() != 1 {
				t.Fatalf("ceiling %s refs=%.130s find=%.130s", ceiling, results["refs"], results["find"])
			}
		})
	}
}

// Recovery must settle the original invocation exactly once, even when
// a lower ceiling withholds the log from the new model request.
func TestRecoveredCommandEvidence(t *testing.T) {
	for _, limit := range []core.PermissionMode{core.PermissionReadOnly, core.PermissionFullAccess} {
		t.Run(string(limit), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			project, _ := testProjectWithProvider()
			p := &planRuntimeProvider{responses: []*model.ModelResponse{
				{Status: "completed", Output: []model.ResponseOutputItem{model.OutputFunctionCall{CallID: "build", Name: "command", Arguments: `{"command":"build","yield_time_ms":5000}`}}},
				completedText("done")}}
			executor := &historyExecutor{}
			dir := t.TempDir()
			open := func() *session.Store {
				t.Helper()
				db, err := session.Open(filepath.Join(dir, "history.db"))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { db.Close() })
				return db
			}
			db := open()
			store := &receiptFailureStore{SessionStore: db, suffix: ":build"}
			cfg := Config{Config: core.Config{
				Workspace: t.TempDir(), StateDir: dir, ProjectConfig: &project,
				ModelProviders: map[string]model.Provider{"stub": p}, SessionStore: store, CommandExecutor: executor,
			}, Memory: mcp.MemoryConfig{Disabled: true}}
			rt, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			id := mustCreatePlanSession(t, rt)
			if err = rt.SetSessionPermissionMode(ctx, id, core.PermissionFullAccess); err != nil {
				t.Fatal(err)
			}
			input, _ := core.NewTaskInput("verify")
			if _, err = rt.RunTask(ctx, core.TaskRequest{SessionID: id, Input: input}); err == nil || !store.failed.Load() {
				t.Fatalf("expected receipt interruption: %v", err)
			}
			if err = rt.Close(ctx); err != nil {
				t.Fatal(err)
			}
			if err = db.Close(); err != nil {
				t.Fatal(err)
			}
			cfg.SessionStore = open()
			rt, err = New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Close(context.Background())
			sr, err := rt.OpenSessionRuntime(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			defer sr.Close(context.Background())
			sub, err := sr.RecoverWithPermissionLimit(ctx, limit)
			if err != nil {
				t.Fatal(err)
			}
			done, err := sr.WaitTurn(ctx, sub.ExecutionID)
			if err != nil || done.Status != core.TaskCompleted || executor.runs.Load() != 1 {
				t.Fatalf("recovery: %s %v, runs %d", done.Status, err, executor.runs.Load())
			}
			reqs := p.snapshotRequests()
			for _, item := range reqs[len(reqs)-1].Input.Items {
				if out, ok := item.(model.InputFunctionCallOutput); ok && out.CallID == "build" {
					var page tool.CommandOutput
					if out.Output.Text == nil || json.Unmarshal([]byte(*out.Output.Text), &page) != nil || page.Command.ExitCode == nil || *page.Command.ExitCode != 7 {
						t.Fatal("lost recorded outcome")
					}
					if strings.Contains(page.Output, "START") != (limit == core.PermissionFullAccess) {
						t.Fatal("recovery ignored current log visibility")
					}
					return
				}
			}
			t.Fatal("missing command receipt")
		})
	}
}

type beforeDiagnosisAdmission struct {
	analysis.Commands
	reload func() error
}

func (c beforeDiagnosisAdmission) CommandEvidence(ctx context.Context, session, execution string, limit int) ([]tool.CommandOutput, error) {
	logs, err := c.Commands.CommandEvidence(ctx, session, execution, limit)
	if err != nil {
		return nil, err
	}
	return logs, c.reload()
}

func TestDiagnosisUsesRetainedCommandEvidence(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	project, _ := testProjectWithProvider()
	p := &planRuntimeProvider{responses: []*model.ModelResponse{
		{Status: "completed", Output: []model.ResponseOutputItem{model.OutputFunctionCall{CallID: "build", Name: "command", Arguments: `{"command":"build","yield_time_ms":5000}`}}},
		completedText("done"), completedText("first report"), completedText("applied"), completedText("empty report")}}
	rt, err := New(Config{Config: core.Config{
		Workspace: t.TempDir(), StateDir: t.TempDir(), ProjectConfig: &project,
		ModelProviders: map[string]model.Provider{"stub": p}, SessionStore: memory.NewSessionStore(), CommandExecutor: &historyExecutor{},
	}, Memory: mcp.MemoryConfig{Disabled: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(context.Background())
	id := mustCreatePlanSession(t, rt)
	if err = rt.SetSessionPermissionMode(ctx, id, core.PermissionFullAccess); err != nil {
		t.Fatal(err)
	}
	input, _ := core.NewTaskInput("build")
	if _, err = rt.RunTask(ctx, core.TaskRequest{SessionID: id, Input: input}); err != nil {
		t.Fatal(err)
	}
	rows, err := rt.ListCommands(ctx, id)
	if err != nil || len(rows) != 1 {
		t.Fatal("missing command", err)
	}
	svc := analysis.Service{Core: rt.Core, Commands: rt}
	check := func(want bool) {
		t.Helper()
		snapshot, err := svc.CollectDiagnosis(ctx, id, "")
		if err != nil {
			t.Fatal(err)
		}
		ev := snapshot.Evidence
		if ev.SourceExecutionID != rows[0].ExecutionID {
			t.Fatal("wrong default execution")
		}
		if (len(ev.CommandLogs) > 0) != want {
			t.Errorf("wrong evidence with ceiling %q: %d logs", svc.Limit, len(ev.CommandLogs))
		}
	}
	check(true)
	svc.Limit = core.PermissionReadOnly
	check(false)
	svc.Limit = core.PermissionFullAccess
	original := project.Models.Providers["stub"]
	changed := original
	changed.BaseURL = "https://other-service.invalid"
	switching := svc
	switching.Commands = beforeDiagnosisAdmission{Commands: rt, reload: func() error {
		project.Models.Providers["stub"] = changed
		_, err := rt.ReloadProjectConfig(ctx, project, "")
		return err
	}}
	_, err = switching.Start(ctx, analysis.Request{Kind: "diagnosis", SourceSessionID: id, SubmissionID: "switch-service"})
	if !errors.Is(err, storage.ErrSourceChanged) {
		t.Fatalf("service change at admission: %v", err)
	}
	check(false)
	project.Models.Providers["stub"] = original
	if _, err = rt.ReloadProjectConfig(ctx, project, ""); err != nil {
		t.Fatal(err)
	}
	check(true)
	wait := func(sid, execution string) {
		t.Helper()
		sr, err := rt.OpenSessionRuntime(ctx, sid)
		if err != nil {
			t.Fatal(err)
		}
		defer sr.Close(context.Background())
		turn, err := sr.WaitTurn(ctx, execution)
		if err != nil || turn.Status != core.TaskCompleted {
			t.Fatalf("turn %s: %v", turn.Status, err)
		}
	}
	report, err := svc.Start(ctx, analysis.Request{Kind: "diagnosis", SourceSessionID: id, SubmissionID: "before-rewind"})
	if err != nil {
		t.Fatal(err)
	}
	wait(report.ID, report.Analysis.ExecutionID)
	reqs := p.snapshotRequests()
	if !strings.Contains(modelRequestText(reqs[len(reqs)-1]), "START") {
		t.Fatal("missing authorized preview")
	}
	sub, err := svc.Apply(ctx, report.ID, "return-report")
	if err != nil {
		t.Fatal(err)
	}
	wait(id, sub.ExecutionID)
	if replay, err := svc.Apply(ctx, report.ID, "return-report"); err != nil || replay.ExecutionID != sub.ExecutionID {
		t.Fatal("handoff not idempotent", err)
	}
	if _, err = rt.RewindSession(ctx, id, 1); err != nil {
		t.Fatal(err)
	}
	check(true)
	if _, err = rt.RewindSession(ctx, id, 1); err != nil {
		t.Fatal(err)
	}
	target, err := svc.Start(ctx, analysis.Request{Kind: "diagnosis", SourceSessionID: id, SubmissionID: "after-rewind"})
	if err != nil {
		t.Fatal(err)
	}
	wait(target.ID, target.Analysis.ExecutionID)
	reqs = p.snapshotRequests()
	last := modelRequestText(reqs[len(reqs)-1])
	if target.Analysis.SourceExecutionID != "" || strings.Contains(last, "START") || strings.Contains(last, rows[0].ExecutionID) {
		t.Fatal("diagnosed a withdrawn execution")
	}
}
