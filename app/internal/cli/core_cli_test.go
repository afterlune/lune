package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/afterlune/lune/app/extensions/mcp"
	workflowplan "github.com/afterlune/lune/app/extensions/workflow/plan"
	core "github.com/afterlune/lune/app/internal/host"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/rewind"
	"github.com/afterlune/lune/app/internal/settings"
	"github.com/afterlune/lune/app/internal/slashcmd"
	"github.com/afterlune/lune/app/internal/taskdiff"
)

type fakeCLICore struct {
	rewindCount       int
	rewindDigest      string
	workspace         string
	inputs            []core.TurnRequest
	firstErr          error
	responses         int
	pending           bool
	discarded         int
	compact           int
	mode              core.PermissionMode
	latest            core.Session
	initialTitle      string
	initialHistory    json.RawMessage
	initialSettings   core.SessionSettings
	initialAgentUsage map[string]core.UsageTotals
	sessions          []core.Session
	sequence          int
	resolved          []bool
	approvalDecisions []publictool.ApprovalDecision
	resolveErr        error
	runtime           *fakeCLIRuntime
	settingsErr       error
	permissionErr     error
	toolchainPaths    []string
}

func TestWriteCLICompactionStatus(t *testing.T) {
	var stderr bytes.Buffer
	writeCLICompactionStatus(&stderr, core.ContextCompactionDetails{Stage: "started", Mode: "local"})
	writeCLICompactionStatus(&stderr, core.ContextCompactionDetails{Stage: "completed", Mode: "local", BeforeTokens: 2400, AfterTokens: 320})
	writeCLICompactionStatus(&stderr, core.ContextCompactionDetails{Stage: "completed", Mode: "server", BeforeTokens: 2400, AfterTokens: 320})
	writeCLICompactionStatus(&stderr, core.ContextCompactionDetails{Stage: "fallback", Mode: "server", Err: "provider rejected context_management"})
	writeCLICompactionStatus(&stderr, core.ContextCompactionDetails{Stage: "fallback", Mode: "local", Err: "local summary remained above target"})
	writeCLICompactionStatus(&stderr, core.ContextCompactionDetails{Stage: "failed", Err: "summary provider unavailable"})
	got := stderr.String()
	for _, want := range []string{
		"Compacting", "2.4k → 320 · Local", "Provider compaction unavailable · Using local summary: provider rejected context_management",
		"Above target · Keeping best summary: local summary remained above target",
		"summary provider unavailable",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("CLI status %q is missing %q", got, want)
		}
	}
	if strings.Contains(got, "2.4k → 320 · Provider") || !strings.Contains(got, "Compacted · Provider · 2.4k before") {
		t.Fatalf("server compaction status reported an unsupported after-token count: %q", got)
	}
}

type failingCLIWriter struct{}

func (failingCLIWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestAwaitCoreExecutionStopsOnStreamAndProgressFailures(t *testing.T) {
	newRuntime := func() *fakeCLIRuntime {
		return &fakeCLIRuntime{turns: map[string]fakeCLITurn{"execution": {done: make(chan struct{})}}}
	}
	t.Run("runtime stream failure", func(t *testing.T) {
		events := make(chan core.Event, 1)
		events <- core.Event{Kind: core.EventRuntimeStreamFailed, Err: "journal unavailable"}
		_, err, interrupted := awaitCoreExecution(context.Background(), newRuntime(), t.TempDir(), "execution", events, nil, io.Discard, nil)
		if err == nil || !strings.Contains(err.Error(), "journal unavailable") || interrupted {
			t.Fatalf("stream failure result = %v, interrupted=%v", err, interrupted)
		}
	})
	t.Run("closed runtime stream", func(t *testing.T) {
		events := make(chan core.Event)
		close(events)
		_, err, interrupted := awaitCoreExecution(context.Background(), newRuntime(), t.TempDir(), "execution", events, nil, io.Discard, nil)
		if err == nil || !strings.Contains(err.Error(), "event stream closed") || interrupted {
			t.Fatalf("closed stream result = %v, interrupted=%v", err, interrupted)
		}
	})
	t.Run("progress write failure", func(t *testing.T) {
		events := make(chan core.Event, 1)
		events <- core.Event{Kind: core.EventModelRetry, Err: "temporary failure"}
		_, err, interrupted := awaitCoreExecution(context.Background(), newRuntime(), t.TempDir(), "execution", events, nil, failingCLIWriter{}, nil)
		if err == nil || !strings.Contains(err.Error(), "broken pipe") || interrupted {
			t.Fatalf("write failure result = %v, interrupted=%v", err, interrupted)
		}
	})
	t.Run("initial progress write failure is not an interruption", func(t *testing.T) {
		_, err, interrupted := awaitCoreExecution(context.Background(), newRuntime(), t.TempDir(), "execution", nil, make(chan cliInputEvent), failingCLIWriter{}, nil)
		if err == nil || !strings.Contains(err.Error(), "broken pipe") || interrupted {
			t.Fatalf("initial write failure result = %v, interrupted=%v", err, interrupted)
		}
	})
}

func TestFormatCLIManualCompactionResult(t *testing.T) {
	tests := []struct {
		name   string
		result core.CompactionResult
		want   string
		avoid  string
	}{
		{
			name:   "local",
			result: core.CompactionResult{Mode: "summary", Turns: 2, Before: 2400, After: 320, Compacted: true},
			want:   "Compacted · 2.4k → 320 · Local",
		},
		{
			name:   "fallback",
			result: core.CompactionResult{Mode: "summary", Turns: 1, Before: 2400, After: 900, Fallback: true, Compacted: true},
			want:   "· Fallback",
		},
		{
			name: "fallback reasons",
			result: core.CompactionResult{
				Mode: "summary", Turns: 1, Before: 104000, After: 73249, Fallback: true, Compacted: true,
				FallbackReason: "provider compaction is unsupported; context remains above target",
			},
			want: "Fallback: provider compaction is unsupported; context remains above target",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := formatCLIManualCompactionResult(test.result)
			if !strings.Contains(got, test.want) {
				t.Fatalf("formatted result = %q, want %q", got, test.want)
			}
			if test.avoid != "" && strings.Contains(got, test.avoid) {
				t.Fatalf("formatted result = %q, must omit %q", got, test.avoid)
			}
		})
	}
}

type blockingCLICore struct {
	*fakeCLICore
	started chan struct{}
}

type approvalCLICore struct {
	*fakeCLICore
	request core.ApprovalRequest
	results chan bool
	emitted chan struct{}
}

func (f *fakeCLICore) LatestSession(context.Context) (core.Session, bool, error) {
	return f.latest, f.latest.ID != "", nil
}

func (f *fakeCLICore) CreateSessionWithSettings(ctx context.Context, history json.RawMessage, settings core.SessionSettings) (core.Session, error) {
	created, err := f.CreateSession(ctx, history)
	if err != nil {
		return created, err
	}
	if settings.ModelProfile == "" && settings.ReasoningEffort == "" {
		return created, nil
	}
	if settings.ModelProfile == "" {
		settings.ModelProfile = created.Settings.ModelProfile
	}
	if err = f.SetSessionSettings(ctx, created.ID, settings); err != nil {
		_ = f.DeleteSession(ctx, created.ID)
		return core.Session{}, err
	}
	return f.latest, nil
}

func (f *fakeCLICore) CreateSession(_ context.Context, history json.RawMessage) (core.Session, error) {
	f.sequence++
	title := f.initialTitle
	if title == "" {
		title = fmt.Sprintf("Session session-%d", f.sequence)
	}
	hist := history
	if (len(hist) == 0 || string(hist) == "null") && len(f.initialHistory) > 0 {
		hist = f.initialHistory
	}
	f.latest = core.Session{
		ID:         fmt.Sprintf("session-%d", f.sequence),
		Title:      title,
		Workspace:  f.workspace,
		History:    append(json.RawMessage(nil), hist...),
		Settings:   f.initialSettings,
		AgentUsage: f.initialAgentUsage,
	}
	return f.latest, nil
}

func (f *fakeCLICore) Compact(context.Context, string) (core.CompactionResult, error) {
	return core.CompactionResult{Turns: f.compact, Compacted: f.compact > 0}, nil
}

func (f *fakeCLICore) Workspace() string {
	if f.workspace != "" {
		return f.workspace
	}
	return `C:\workspace`
}

func (f *fakeCLICore) OpenSessionRuntime(_ context.Context, sessionID string) (cliRuntime, error) {
	if f.runtime == nil {
		f.runtime = newFakeCLIRuntime(f, sessionID, nil)
	} else {
		f.runtime.sessionID = sessionID
	}
	return f.runtime, nil
}

func (f *fakeCLICore) PermissionMode() core.PermissionMode {
	if f.mode == "" {
		return core.PermissionWorkspace
	}
	return f.mode
}

func (f *fakeCLICore) SetPermissionMode(mode core.PermissionMode) error {
	if f.permissionErr != nil && mode == core.PermissionReadOnly {
		return f.permissionErr
	}
	switch mode {
	case core.PermissionReadOnly, core.PermissionWorkspace, core.PermissionFullAccess:
		f.mode = mode
		return nil
	default:
		return errors.New("invalid permission mode")
	}
}

func (f *fakeCLICore) GetSession(_ context.Context, id string) (core.Session, error) {
	if f.latest.ID == id {
		return f.latest, nil
	}
	if id == "non-existent" {
		return core.Session{}, errors.New("not found")
	}
	if len(f.sessions) > 0 {
		for _, s := range f.sessions {
			if s.ID == id {
				return s, nil
			}
		}
		return core.Session{}, errors.New("not found")
	}
	return core.Session{ID: id, Title: "Session " + id}, nil
}

func (f *fakeCLICore) ListSessions(_ context.Context, limit int, reverse bool) ([]core.Session, error) {
	if len(f.sessions) > 0 {
		return f.sessions, nil
	}
	if f.latest.ID != "" {
		return []core.Session{f.latest}, nil
	}
	return []core.Session{{ID: "sess-1", Title: "First Session"}}, nil
}

func (f *fakeCLICore) ForkSession(_ context.Context, sessionID string) (core.Session, error) {
	f.sequence++
	f.latest = core.Session{ID: fmt.Sprintf("session-%d", f.sequence), Title: "Fork of " + sessionID}
	return f.latest, nil
}

func (f *fakeCLICore) DeleteSession(_ context.Context, sessionID string) error {
	var updated []core.Session
	for _, s := range f.sessions {
		if s.ID != sessionID {
			updated = append(updated, s)
		}
	}
	f.sessions = updated
	if f.latest.ID == sessionID {
		f.latest = core.Session{}
	}
	return nil
}

func (f *fakeCLICore) SetSessionPermissionMode(ctx context.Context, id string, mode core.PermissionMode) error {
	if f.permissionErr != nil {
		return f.permissionErr
	}
	s, err := f.GetSession(ctx, id)
	if err != nil {
		return err
	}
	s.Settings.PermissionMode = string(mode)
	return f.SetSessionSettings(ctx, id, s.Settings)
}

func (f *fakeCLICore) RewindSessionIfCurrent(_ context.Context, sessionID string, turns int, digest string) (int, error) {
	f.rewindCount, f.rewindDigest = turns, digest
	return turns, nil
}

func (f *fakeCLICore) SetSessionTitle(_ context.Context, sessionID, title string) error {
	f.latest.Title = title
	return nil
}

func (f *fakeCLICore) DefaultModelProfile() string { return f.initialSettings.ModelProfile }
func (f *fakeCLICore) ListModelProfiles() []core.ModelOption {
	return []core.ModelOption{
		{Profile: "primary", Provider: "mock", Model: "mock-model"},
		{Profile: "fast", Provider: "mock", Model: "mock-fast"},
	}
}

func (f *fakeCLICore) ModelForSession(_ context.Context, sessionID string) string {
	return "mock-model"
}

func (f *fakeCLICore) ProjectContextDefaults() core.ContextDefaults {
	return core.ContextDefaults{}
}

func (f *fakeCLICore) SetSessionSettings(_ context.Context, sessionID string, settings core.SessionSettings) error {
	if f.settingsErr != nil {
		return f.settingsErr
	}
	if settings.ModelProfile != "" {
		valid := false
		for _, profile := range f.ListModelProfiles() {
			if profile.Profile == settings.ModelProfile {
				valid = true
				break
			}
		}
		if !valid {
			return fmt.Errorf("unknown model profile %q", settings.ModelProfile)
		}
	}
	if f.latest.ID == sessionID {
		f.latest.Settings = settings
	}
	for i := range f.sessions {
		if f.sessions[i].ID == sessionID {
			f.sessions[i].Settings = settings
		}
	}
	return nil
}

func (f *fakeCLICore) MCPServers() []mcp.ServerStatus {
	return []mcp.ServerStatus{
		{Name: "test-mcp", Transport: "stdio", Command: "test-cmd", Enabled: true, Connected: true, ToolCount: 3},
	}
}

func (f *fakeCLICore) EnableMCPServer(name string) error {
	return nil
}

func (f *fakeCLICore) DisableMCPServer(name string) error {
	return nil
}

func (f *fakeCLICore) AuthenticateMCPServer(_ context.Context, name string) error {
	return nil
}

func (f *fakeCLICore) CommandToolchainPaths() []string {
	return append([]string(nil), f.toolchainPaths...)
}

func (f *fakeCLICore) SetCommandToolchainPaths(paths []string) error {
	f.toolchainPaths = append([]string(nil), paths...)
	return nil
}

func cliResponse(text string) json.RawMessage {
	encoded, _ := json.Marshal(map[string]any{"output": []any{map[string]any{
		"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": text}},
	}}})
	return encoded
}

func (f *approvalCLICore) OpenSessionRuntime(_ context.Context, sessionID string) (cliRuntime, error) {
	return newFakeCLIRuntime(f.fakeCLICore, sessionID, f), nil
}

type fakeCLIRuntime struct {
	client    *fakeCLICore
	sessionID string
	approval  *approvalCLICore
	mu        sync.Mutex
	sequence  int
	active    string
	status    core.TaskStatus
	cancels   map[string]context.CancelFunc
	turns     map[string]fakeCLITurn
	events    chan core.Event
	runner    func(context.Context, core.TurnRequest) (json.RawMessage, error)
	commands  []core.CommandInfo
	outputs   map[string]string
}

type fakeCLITurn struct {
	done   chan struct{}
	result core.TurnResult
	err    error
}

func newFakeCLIRuntime(client *fakeCLICore, sessionID string, approval *approvalCLICore) *fakeCLIRuntime {
	return &fakeCLIRuntime{client: client, sessionID: sessionID, approval: approval,
		cancels: make(map[string]context.CancelFunc), turns: make(map[string]fakeCLITurn),
		outputs: make(map[string]string)}
}

func (r *fakeCLIRuntime) Close(context.Context) error { return nil }
func (r *fakeCLIRuntime) SessionID() string           { return r.sessionID }

func (r *fakeCLIRuntime) SubmitTurn(_ context.Context, request core.TurnRequest, _ core.SubmissionMode) (core.TurnSubmission, error) {
	r.client.inputs = append(r.client.inputs, request)
	r.client.responses++
	r.mu.Lock()
	r.sequence++
	executionID := fmt.Sprintf("execution-%d", r.sequence)
	ctx, cancel := context.WithCancel(context.Background())
	turn := fakeCLITurn{done: make(chan struct{})}
	r.turns[executionID] = turn
	r.cancels[executionID] = cancel
	r.active, r.status = executionID, core.TaskRunning
	r.mu.Unlock()
	go func() {
		var response json.RawMessage
		var err error
		paused := false
		switch {
		case r.approval != nil && request.NoInteractiveDecisions:
			response = cliResponse("approved=false")
			r.client.resolved = append(r.client.resolved, false)
			paused = true
			if r.events != nil {
				r.events <- core.Event{Kind: core.EventExternalWaitRequired, ExecutionID: executionID}
			}
		case r.approval != nil:
			if r.events != nil {
				r.events <- core.Event{Kind: core.EventApprovalRequired, ExecutionID: executionID, Approval: &r.approval.request}
			}
			close(r.approval.emitted)
			select {
			case allowed := <-r.approval.results:
				response = cliResponse(fmt.Sprintf("approved=%t", allowed))
			case <-ctx.Done():
				err = ctx.Err()
			}
		case r.runner != nil:
			response, err = r.runner(ctx, request)
		case r.client.responses == 1 && r.client.firstErr != nil:
			err = r.client.firstErr
		default:
			response = cliResponse("reply")
		}
		r.mu.Lock()
		turn := r.turns[executionID]
		status := core.TaskCompleted
		if paused {
			status = core.TaskPaused
		} else if err != nil {
			status = core.TaskFailed
		}
		turn.result, turn.err = core.TurnResult{ExecutionID: executionID, Status: status, Response: response}, err
		r.turns[executionID] = turn
		r.active, r.status = "", status
		close(turn.done)
		r.mu.Unlock()
		cancel()
	}()
	return core.TurnSubmission{Status: core.SubmissionAccepted, ExecutionID: executionID}, nil
}

func (r *fakeCLIRuntime) WaitTurn(ctx context.Context, id string) (core.TurnResult, error) {
	r.mu.Lock()
	turn, ok := r.turns[id]
	r.mu.Unlock()
	if !ok {
		return core.TurnResult{}, core.ErrTurnNotFound
	}
	select {
	case <-turn.done:
		r.mu.Lock()
		turn = r.turns[id]
		r.mu.Unlock()
		return turn.result, turn.err
	case <-ctx.Done():
		return core.TurnResult{}, ctx.Err()
	}
}

func (r *fakeCLIRuntime) SubscribeEvents(ctx context.Context, afterCursor int64) (<-chan core.Event, error) {
	events := make(chan core.Event, 4)
	r.events = events
	if afterCursor == 0 && r.client.pending {
		events <- core.Event{Kind: core.EventTaskFinished, ExecutionID: "execution-paused", Status: core.TaskPaused, Cursor: 1}
	}
	go func() { <-ctx.Done(); close(events) }()
	return events, nil
}

func (r *fakeCLIRuntime) State(context.Context) (core.RuntimeState, error) {
	r.mu.Lock()
	status, active := r.status, r.active
	r.mu.Unlock()
	if r.client.pending {
		status = core.TaskPaused
		active = "execution-paused"
	}
	return core.RuntimeState{Task: core.TaskState{SessionID: r.sessionID, Status: status, ExecutionID: active}}, nil
}

func (r *fakeCLIRuntime) PauseRunning(ctx context.Context, id string) (bool, error) {
	return r.Interrupt(ctx, id)
}
func (r *fakeCLIRuntime) CancelWaitingTurns(context.Context, []string) ([]string, error) {
	return nil, nil
}

func (r *fakeCLIRuntime) Interrupt(_ context.Context, id string) (bool, error) {
	r.mu.Lock()
	cancel := r.cancels[id]
	r.mu.Unlock()
	if cancel == nil {
		return false, nil
	}
	cancel()
	return true, nil
}

func (r *fakeCLIRuntime) DiscardPaused(context.Context) (bool, error) {
	if !r.client.pending {
		return false, nil
	}
	r.client.pending = false
	r.client.discarded++
	return true, nil
}

func (r *fakeCLIRuntime) ResolveApproval(id string, allowed bool) error {
	if r.client.resolveErr != nil {
		return r.client.resolveErr
	}
	if r.approval != nil && id != r.approval.request.ID {
		return fmt.Errorf("unexpected approval id %q", id)
	}
	r.client.resolved = append(r.client.resolved, allowed)
	if r.approval != nil {
		r.approval.results <- allowed
	}
	return nil
}

func (r *fakeCLIRuntime) ResolveApprovalDecision(_ context.Context, id string, decision publictool.ApprovalDecision) error {
	allowed := decision != publictool.ApprovalDeny
	if err := r.ResolveApproval(id, allowed); err != nil {
		return err
	}
	r.client.approvalDecisions = append(r.client.approvalDecisions, decision)
	return nil
}

func (r *fakeCLIRuntime) ListCommands(_ context.Context) ([]core.CommandInfo, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	res := make([]core.CommandInfo, len(r.commands))
	copy(res, r.commands)
	return res, nil
}

func (r *fakeCLIRuntime) ReadCommand(_ context.Context, id string, _ core.CommandReadOptions) (core.CommandOutput, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, cmd := range r.commands {
		if cmd.ID == id {
			out := r.outputs[id]
			return core.CommandOutput{Command: cmd, Output: out}, nil
		}
	}
	return core.CommandOutput{}, errors.New("command not found")
}

func (r *fakeCLIRuntime) StopCommand(_ context.Context, id string) (core.CommandOutput, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, cmd := range r.commands {
		if cmd.ID == id {
			r.commands[i].Status = core.CommandCancelled
			now := time.Now()
			r.commands[i].FinishedAt = now
			return core.CommandOutput{Command: r.commands[i]}, nil
		}
	}
	return core.CommandOutput{}, errors.New("command not found")
}

func (f *blockingCLICore) OpenSessionRuntime(_ context.Context, sessionID string) (cliRuntime, error) {
	runtime := newFakeCLIRuntime(f.fakeCLICore, sessionID, nil)
	runtime.runner = func(ctx context.Context, _ core.TurnRequest) (json.RawMessage, error) {
		close(f.started)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return runtime, nil
}

func newApprovalCLICore(request core.ApprovalRequest) *approvalCLICore {
	return &approvalCLICore{
		fakeCLICore: &fakeCLICore{},
		request:     request,
		results:     make(chan bool, 1),
		emitted:     make(chan struct{}),
	}
}

func runCLI(t *testing.T, client cliCore, input string, watchKeys keyEventWatcher) (string, string) {
	t.Helper()
	// Most CLI tests exercise in-session behavior, so seed a persisted session first
	// and reuse the fake's existing session when one is already set up.
	seed := core.Session{}
	if latest, ok, err := client.LatestSession(context.Background()); err == nil && ok {
		seed = latest
	}
	if seed.ID == "" {
		created, err := client.CreateSessionWithSettings(context.Background(), nil, core.SessionSettings{})
		if err != nil {
			t.Fatalf("create session: %v", err)
		}
		seed = created
	}
	return runCLIWithOptions(t, client, input, watchKeys, LaunchOptions{SessionID: seed.ID})
}

// runCLIDraft runs the chat loop against a draft session that has no persisted row.
func runCLIDraft(t *testing.T, client cliCore, input string, watchKeys keyEventWatcher) (string, string) {
	t.Helper()
	return runCLIWithOptions(t, client, input, watchKeys, LaunchOptions{})
}

func runCLIWithOptions(t *testing.T, client cliCore, input string, watchKeys keyEventWatcher, opts LaunchOptions) (string, string) {
	t.Helper()
	var stdout, stderr strings.Builder
	if err := runCoreChatLoopWithOptions(client, bufio.NewReader(strings.NewReader(input)), &stdout, &stderr, watchKeys, opts); err != nil {
		t.Fatalf("runCoreChatLoopWithOptions: %v", err)
	}
	return stdout.String(), stderr.String()
}

func TestCLIPermissionsCommandSupportsWorkspaceMode(t *testing.T) {
	client := &fakeCLICore{}
	var stdout, stderr bytes.Buffer
	handleCoreCLIPermissions(client, "/permissions workspace", &stdout, &stderr)
	if client.PermissionMode() != core.PermissionWorkspace {
		t.Fatalf("permission mode = %q, want workspace", client.PermissionMode())
	}
	if !strings.Contains(stdout.String(), "workspace") || stderr.Len() != 0 {
		t.Fatalf("stdout=%q stderr=%q, want workspace mode confirmation", stdout.String(), stderr.String())
	}

	// Retired modes are rejected instead of silently mapped.
	for _, retired := range []string{"ask", "auto"} {
		stderr.Reset()
		handleCoreCLIPermissions(client, "/permissions "+retired, &stdout, &stderr)
		if client.PermissionMode() != core.PermissionWorkspace {
			t.Fatalf("permission mode = %q, want workspace unchanged after rejected %q", client.PermissionMode(), retired)
		}
		if !strings.Contains(stderr.String(), "unknown permission mode") {
			t.Fatalf("/permissions %s stderr=%q, want an unknown-mode error", retired, stderr.String())
		}
	}

	// Any other value is rejected with the accepted modes instead of being
	// forwarded to Core.
	stderr.Reset()
	handleCoreCLIPermissions(client, "/permissions nonsense", &stdout, &stderr)
	if !strings.Contains(stderr.String(), "read-only, workspace, full-access") {
		t.Fatalf("stderr=%q, want the accepted modes listed", stderr.String())
	}

	stdout.Reset()
	handleCoreCLIPermissions(client, "/permissions", &stdout, &stderr)
	for _, mode := range []string{"read-only", "workspace", "full-access"} {
		if !strings.Contains(stdout.String(), mode) {
			t.Errorf("permission list %q does not contain %q", stdout.String(), mode)
		}
	}

	stderr.Reset()
	handleCoreCLIPermissions(client, "/permissions full-access", &stdout, &stderr)
	if client.PermissionMode() != core.PermissionFullAccess || stderr.Len() != 0 {
		t.Fatalf("mode=%q stderr=%q, want full-access", client.PermissionMode(), stderr.String())
	}
}

func TestCLIToolchainsCommand(t *testing.T) {
	store, err := settings.Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	client := &fakeCLICore{workspace: t.TempDir()}
	opts := LaunchOptions{Toolchains: client, preferences: store}
	var stdout, stderr bytes.Buffer

	handleCoreCLIToolchains(client.Workspace(), opts, "/toolchains", &stdout, &stderr)
	if !strings.Contains(stdout.String(), "No command toolchains configured") {
		t.Fatalf("unexpected output for /toolchains: %s", stdout.String())
	}

	stdout.Reset()
	handleCoreCLIToolchains(client.Workspace(), opts, "/toolchains detect", &stdout, &stderr)
	if !strings.Contains(stdout.String(), "Detected") && !strings.Contains(stdout.String(), "No host toolchains") {
		t.Fatalf("unexpected output for /toolchains detect: %s", stdout.String())
	}

	stdout.Reset()
	handleCoreCLIToolchains(client.Workspace(), opts, "/toolchains refresh", &stdout, &stderr)
	if !strings.Contains(stdout.String(), "Refreshed toolchains") {
		t.Fatalf("unexpected output for /toolchains refresh: %s", stdout.String())
	}

	stderr.Reset()
	handleCoreCLIToolchains(client.Workspace(), opts, "/toolchains invalid", &stdout, &stderr)
	if !strings.Contains(stderr.String(), "usage: /toolchains") {
		t.Fatalf("unexpected error for invalid subcommand: %s", stderr.String())
	}

	// Closing the actual store fails the write before any activation.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	client.toolchainPaths = []string{"unchanged"}
	stdout.Reset()
	stderr.Reset()
	handleCoreCLIToolchains(client.Workspace(), opts, "/toolchains refresh", &stdout, &stderr)
	if stdout.Len() != 0 || !strings.Contains(stderr.String(), "Failed to save toolchains") ||
		len(client.toolchainPaths) != 1 || client.toolchainPaths[0] != "unchanged" {
		t.Fatalf("refresh changed live grants or hid a write failure: %v %q %q", client.toolchainPaths, stdout.String(), stderr.String())
	}
}

func TestCLIPermissionsTableKeepsFrontendsOnOneParser(t *testing.T) {
	for _, raw := range []string{"ask", "auto", "nonsense", "readonly", "full_access"} {
		client := &fakeCLICore{}
		initial := client.PermissionMode()
		var stdout, stderr bytes.Buffer
		handleCoreCLIPermissions(client, "/permissions "+raw, &stdout, &stderr)
		if client.PermissionMode() != initial {
			t.Fatalf("/permissions %s reached Core and changed it to %q", raw, client.PermissionMode())
		}
		if !strings.Contains(stderr.String(), "unknown permission mode") {
			t.Fatalf("/permissions %s: stderr=%q, want an unknown-mode error", raw, stderr.String())
		}
	}
}

func TestCLIHelpListsEveryRegistryCommand(t *testing.T) {
	stdout, stderr := runCLI(t, &fakeCLICore{}, "/help\n/exit\n", nil)
	for _, command := range slashcmd.For(slashcmd.TargetCLI) {
		if !strings.Contains(stdout, command.Usage) {
			t.Errorf("help output is missing usage %q", command.Usage)
		}
		if !strings.Contains(stdout, command.Description) {
			t.Errorf("help output is missing description for %q", command.Name)
		}
	}
	if strings.TrimSpace(stderr) != "" {
		t.Fatalf("unexpected stderr: %s", stderr)
	}
}

func TestChatLoopHelpListsCommandsWithoutStartingTask(t *testing.T) {
	client := &fakeCLICore{}
	stdout, stderr := runCLI(t, client, "/help\n/exit\n", nil)

	for _, expected := range []string{
		"Available commands:",
		"/help",
		"/permissions [mode]",
		"/resume [--all] [id|prefix]",
		"/compact",
		"read-only, workspace, full-access",
	} {
		if !strings.Contains(stdout, expected) {
			t.Errorf("help output %q is missing %q", stdout, expected)
		}
	}
	if strings.Contains(stdout, "/open") {
		t.Fatalf("help output still exposes the removed /open command: %q", stdout)
	}
	if strings.Contains(stdout, "/continue") || strings.Contains(stdout, "/discard") {
		t.Fatalf("help output still exposes removed paused-task commands: %q", stdout)
	}
	if client.responses != 0 || len(client.inputs) != 0 {
		t.Fatalf("help started a task: responses=%d inputs=%#v", client.responses, client.inputs)
	}
	if got := strings.Count(stdout, "> "); got != 2 {
		t.Errorf("prompt count = %d, want help to return to the input loop", got)
	}
	if stderr != "" {
		t.Fatalf("unexpected stderr: %s", stderr)
	}
}

func TestCLIUnknownSlashTextSubmitsPrompt(t *testing.T) {
	client := &fakeCLICore{}
	_, stderr := runCLI(t, client, "/open session-2\n/continue\n/discard\n/home/iacsadmin/notes.txt 看一下这个文件\n/exit\n", nil)
	if stderr != "" {
		t.Fatalf("stderr = %q, want slash-prefixed text submitted without errors", stderr)
	}
	if len(client.inputs) != 4 {
		t.Fatalf("inputs = %#v, want every unregistered slash-prefixed line treated as a prompt", client.inputs)
	}
	if got := string(client.inputs[0].Input.Raw); got != `"/open session-2"` {
		t.Fatalf("first prompt = %s, want the removed /open line kept verbatim", got)
	}
	if got := string(client.inputs[1].Input.Raw); got != `"/continue"` {
		t.Fatalf("second prompt = %s, want the removed continue command kept as ordinary text", got)
	}
	if got := string(client.inputs[2].Input.Raw); got != `"/discard"` {
		t.Fatalf("third prompt = %s, want the removed discard command kept as ordinary text", got)
	}
	if got := string(client.inputs[3].Input.Raw); !strings.Contains(got, "/home/iacsadmin/notes.txt") {
		t.Fatalf("fourth prompt = %s, want the pasted absolute path", got)
	}
}

func TestChatLoopReadsTextAndJSONUntilExit(t *testing.T) {
	client := &fakeCLICore{}
	input := "hello\n" + `[{"type":"message","role":"user","content":[{"type":"input_text","text":"inspect"},{"type":"input_video","video_url":"clip"}]}]` + "\n/exit\nignored\n"
	stdout, stderr := runCLI(t, client, input, nil)
	if len(client.inputs) != 2 {
		t.Fatalf("got %d calls, want 2", len(client.inputs))
	}
	if string(client.inputs[0].Input.Raw) != `"hello"` {
		t.Fatalf("first input = %s, want encoded text hello", client.inputs[0].Input.Raw)
	}
	if !strings.Contains(string(client.inputs[1].Input.Raw), `"type":"input_video"`) {
		t.Fatalf("unknown modality was not preserved: %s", client.inputs[1].Input.Raw)
	}
	if got := strings.Count(stdout, "reply\n"); got != 2 {
		t.Fatalf("printed replies = %d, want 2", got)
	}
	if stderr != "" {
		t.Fatalf("unexpected stderr: %s", stderr)
	}
}

func TestChatLoopExitsAtEOFAndHandlesFinalLine(t *testing.T) {
	client := &fakeCLICore{}
	runCLI(t, client, "last input", nil)
	if len(client.inputs) != 1 || string(client.inputs[0].Input.Raw) != `"last input"` {
		t.Fatalf("unexpected inputs: %#v", client.inputs)
	}
}

func TestChatLoopContinuesAfterRequestError(t *testing.T) {
	client := &fakeCLICore{firstErr: errors.New("temporary API error")}
	stdout, stderr := runCLI(t, client, "first\nsecond\n/exit\n", nil)
	if len(client.inputs) != 2 {
		t.Fatalf("calls = %d, want 2", len(client.inputs))
	}
	if !strings.Contains(stderr, "temporary API error") || !strings.Contains(stdout, "reply") {
		t.Fatalf("stderr=%q stdout=%q", stderr, stdout)
	}
}

func TestChatLoopEscapeCancelsActiveTaskAndReturnsToPrompt(t *testing.T) {
	previous := slog.Default()
	logs := &bytes.Buffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	client := &blockingCLICore{fakeCLICore: &fakeCLICore{}, started: make(chan struct{})}
	keyEvents := make(chan cliInputEvent, 1)
	watchKeys := func() (<-chan cliInputEvent, func(), error) { return keyEvents, func() {}, nil }
	go func() {
		<-client.started
		keyEvents <- cliInputEvent{escape: true}
	}()

	stdout, stderr := runCLI(t, client, "long task\n/exit\n", watchKeys)
	if got := strings.Count(stdout, "> "); got != 2 {
		t.Fatalf("prompt count = %d, want 2 after returning to prompt: %q", got, stdout)
	}
	if !strings.Contains(stdout, "Task interrupted.") {
		t.Fatalf("stdout = %q, want interruption status", stdout)
	}
	if !strings.Contains(stderr, "Esc interrupt") || strings.Contains(stderr, "context canceled") {
		t.Fatalf("stderr = %q, want Esc status without cancellation error", stderr)
	}
	if !strings.Contains(logs.String(), "task interrupted by user") || !strings.Contains(logs.String(), "source=escape") {
		t.Fatalf("logs = %q, want the Esc interruption event", logs.String())
	}
}

func TestChatLoopInteractiveApprovalPreservesDecisionScope(t *testing.T) {
	for _, test := range []struct {
		name     string
		key      rune
		allowed  bool
		decision publictool.ApprovalDecision
	}{
		{name: "uppercase approve", key: 'Y', allowed: true, decision: publictool.ApprovalAllowOnce},
		{name: "lowercase deny", key: 'n', allowed: false, decision: publictool.ApprovalDeny},
		{name: "digit 1 approve once", key: '1', allowed: true, decision: publictool.ApprovalAllowOnce},
		{name: "digit 2 allow session", key: '2', allowed: true, decision: publictool.ApprovalAllowSession},
		{name: "lowercase s allow session", key: 's', allowed: true, decision: publictool.ApprovalAllowSession},
		{name: "digit 3 deny", key: '3', allowed: false, decision: publictool.ApprovalDeny},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := newApprovalCLICore(core.ApprovalRequest{
				ID: "approval-1", Tool: "command", Arguments: json.RawMessage("{\"command\":\"git status\"}"),
			})
			keyEvents := make(chan cliInputEvent, 1)
			watchKeys := func() (<-chan cliInputEvent, func(), error) { return keyEvents, func() {}, nil }
			go func() {
				<-client.emitted
				keyEvents <- cliInputEvent{rune: test.key}
			}()

			stdout, stderr := runCLI(t, client, "run command\n/exit\n", watchKeys)
			if len(client.resolved) != 1 || client.resolved[0] != test.allowed {
				t.Fatalf("resolved approvals = %v, want [%v]", client.resolved, test.allowed)
			}
			if len(client.approvalDecisions) != 1 || client.approvalDecisions[0] != test.decision {
				t.Fatalf("approval decisions = %v, want [%v]", client.approvalDecisions, test.decision)
			}
			if !strings.Contains(stdout, fmt.Sprintf("approved=%t", test.allowed)) {
				t.Fatalf("stdout = %q, want approval result %v", stdout, test.allowed)
			}
			for _, expected := range []string{
				"1/Y Allow once",
				"Command: git status",
				"same action this session",
			} {
				if !strings.Contains(stderr, expected) {
					t.Errorf("stderr = %q, missing %q", stderr, expected)
				}
			}
			if test.allowed && !strings.Contains(stderr, "Approved this tool call once.") && !strings.Contains(stderr, "Approved for this session.") {
				t.Errorf("stderr = %q, missing approval confirmation", stderr)
			}
			if !test.allowed && !strings.Contains(stderr, "Denied this tool call.") {
				t.Errorf("stderr = %q, missing denial confirmation", stderr)
			}
		})
	}
}

func TestChatLoopPathApprovalPreservesDecisionScope(t *testing.T) {
	for _, test := range []struct {
		name     string
		key      rune
		decision publictool.ApprovalDecision
	}{
		{name: "digit 1 allows once", key: '1', decision: publictool.ApprovalAllowOnce},
		{name: "lowercase y allows once", key: 'y', decision: publictool.ApprovalAllowOnce},
		{name: "digit 2 grants session", key: '2', decision: publictool.ApprovalAllowSession},
		{name: "lowercase s grants session", key: 's', decision: publictool.ApprovalAllowSession},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := newApprovalCLICore(core.ApprovalRequest{
				ID:        "approval-path-1",
				Tool:      "read_file",
				Arguments: json.RawMessage(`{"path":"/srv/outside/notes.txt"}`),
				PathGrant: &publictool.PathGrant{Path: "/srv/outside", Access: publictool.PathRead},
			})
			keyEvents := make(chan cliInputEvent, 1)
			watchKeys := func() (<-chan cliInputEvent, func(), error) { return keyEvents, func() {}, nil }
			go func() {
				<-client.emitted
				keyEvents <- cliInputEvent{rune: test.key}
			}()

			_, stderr := runCLI(t, client, "read the outside notes\n/exit\n", watchKeys)
			if len(client.approvalDecisions) != 1 || client.approvalDecisions[0] != test.decision {
				t.Fatalf("approval decisions = %v, want [%v]", client.approvalDecisions, test.decision)
			}
			if !strings.Contains(stderr, "and its subdirectories") {
				t.Errorf("stderr = %q, missing directory grant scope", stderr)
			}
		})
	}
}

func TestChatLoopDeniesApprovalWithoutInteractiveInput(t *testing.T) {
	for _, test := range []struct {
		name  string
		watch keyEventWatcher
	}{
		{name: "non tty"},
		{
			name: "keyboard initialization failure",
			watch: func() (<-chan cliInputEvent, func(), error) {
				return nil, func() {}, errors.New("keyboard unavailable")
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := newApprovalCLICore(core.ApprovalRequest{
				ID: "approval-1", Tool: "web_fetch", Arguments: json.RawMessage("{\"url\":\"https://example.com/path\"}"),
			})
			stdout, stderr := runCLI(t, client, "fetch page\n/exit\n", test.watch)
			if len(client.resolved) != 1 || client.resolved[0] {
				t.Fatalf("resolved approvals = %v, want one denial", client.resolved)
			}
			if !strings.Contains(stdout, "approved=false") {
				t.Fatalf("stdout = %q, want denied result", stdout)
			}
			for _, expected := range []string{"Task paused for external_wait_required"} {
				if !strings.Contains(stderr, expected) {
					t.Errorf("stderr = %q, missing %q", stderr, expected)
				}
			}
			if test.name == "keyboard initialization failure" && !strings.Contains(stderr, "keyboard input unavailable") {
				t.Errorf("stderr = %q, missing keyboard warning", stderr)
			}
		})
	}
}

func TestChatLoopDeniesApprovalWhenKeyboardStreamCloses(t *testing.T) {
	client := newApprovalCLICore(core.ApprovalRequest{
		ID: "approval-1", Tool: "write_file", Arguments: json.RawMessage("{\"path\":\"notes.txt\"}"),
	})
	keyEvents := make(chan cliInputEvent, 1)
	watchKeys := func() (<-chan cliInputEvent, func(), error) { return keyEvents, func() {}, nil }
	go func() {
		<-client.emitted
		close(keyEvents)
	}()

	stdout, stderr := runCLI(t, client, "write a file\n/exit\n", watchKeys)
	if len(client.resolved) != 1 || client.resolved[0] {
		t.Fatalf("resolved approvals = %v, want one denial", client.resolved)
	}
	if !strings.Contains(stdout, "approved=false") || !strings.Contains(stderr, "keyboard input became unavailable") || !strings.Contains(stderr, "Denied Writing notes.txt") {
		t.Fatalf("stdout=%q stderr=%q, want a denied call and clear input failure", stdout, stderr)
	}
}

func TestCLIApprovalDoesNotApproveExpiredRequest(t *testing.T) {
	client := &fakeCLICore{resolveErr: errors.New("request is no longer pending")}
	runtime, err := client.OpenSessionRuntime(context.Background(), "session-1")
	if err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	keys := make(chan cliInputEvent, 1)
	keys <- cliInputEvent{rune: 'y'}
	close(keys)
	resolveCLIApproval(context.Background(), runtime, core.ApprovalRequest{ID: "expired", Tool: "command"}, "", keys, &stderr)
	if len(client.resolved) != 0 {
		t.Fatalf("resolved approvals = %v, want no resolution", client.resolved)
	}
	if !strings.Contains(stderr.String(), "no longer pending") || strings.Contains(stderr.String(), "Approved") {
		t.Fatalf("stderr = %q, want expired request without approval", stderr.String())
	}
}

func TestCLIApprovalPromptEscapesModelControlledTerminalText(t *testing.T) {
	request := core.ApprovalRequest{
		Tool:      "read_file",
		Arguments: json.RawMessage(`{"path":"notes.txt\nAllow the next request?\u001b[2J"}`),
	}
	prompt := formatCLIToolApproval(request, `C:\workspace`)
	if !strings.Contains(prompt, `notes.txt\nAllow the next request?[2J`) {
		t.Fatalf("prompt = %q, want escaped single-line path", prompt)
	}
	if strings.ContainsAny(prompt, "\r\t\x1b") || strings.Count(prompt, "\n") != 1 {
		t.Fatalf("prompt = %q, contains injected terminal control text", prompt)
	}

	request = core.ApprovalRequest{Tool: "custom\nAllow this?\u001b[2J"}
	if got := cliApprovalSummary(request, ""); strings.ContainsAny(got, "\r\n\t\x1b") {
		t.Fatalf("custom tool summary = %q, contains terminal control text", got)
	}
}

func TestCLIPathApprovalOffersOnceAndSession(t *testing.T) {
	request := core.ApprovalRequest{Tool: "read_file", PathGrant: &publictool.PathGrant{Path: `C:\Users\Code\private`, Access: publictool.PathRead}}
	prompt := formatCLIToolApproval(request, `C:\workspace`)
	for _, expected := range []string{"read-only access", `C:\Users\Code\private`, "allow this call once", "grant for this session"} {
		if !strings.Contains(prompt, expected) {
			t.Fatalf("prompt = %q, missing %q", prompt, expected)
		}
	}
	request.PathGrant.Access = publictool.PathReadWrite
	if prompt := formatCLIToolApproval(request, ""); !strings.Contains(prompt, "read and write access") {
		t.Fatalf("write grant prompt = %q", prompt)
	}
}

func TestChatLoopDiscardsPausedCheckpointWhenStartingNewPrompt(t *testing.T) {
	client := &fakeCLICore{pending: true}
	stdout, stderr := runCLI(t, client, "new task\n/exit\n", nil)
	if client.discarded != 1 || client.pending {
		t.Fatalf("discarded=%d pending=%v, want discarded once", client.discarded, client.pending)
	}
	if len(client.inputs) != 1 || string(client.inputs[0].Input.Raw) != `"new task"` {
		t.Fatalf("responder inputs = %#v, want new task after discard", client.inputs)
	}
	if stderr != "" {
		t.Fatalf("stderr = %q, want no pending-task error", stderr)
	}
	if !strings.Contains(stdout, "Discarded the paused checkpoint; starting a new turn.") {
		t.Fatalf("stdout = %q, want checkpoint discard confirmation", stdout)
	}
}

func TestCLICleanLaunchKeepsDraftUntilFirstPrompt(t *testing.T) {
	client := &fakeCLICore{
		latest: core.Session{ID: "old-session-123", Title: "Old Session"},
	}
	// Launching and exiting without a prompt must not create a session.
	stdout, stderr := runCLIDraft(t, client, "/exit\n", nil)
	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}
	if strings.Contains(stdout, "session-") {
		t.Fatalf("stdout = %q, want no session banner", stdout)
	}
	if client.sequence != 0 {
		t.Fatalf("client.sequence = %d, want 0 (no session created on launch)", client.sequence)
	}
	if client.latest.ID != "old-session-123" {
		t.Fatalf("latest session ID = %q, want the previous session untouched", client.latest.ID)
	}

	// The first prompt creates exactly one session and runs the turn in it.
	client.latest = core.Session{ID: "old-session-123", Title: "Old Session"}
	stdout, stderr = runCLIDraft(t, client, "hello\n/exit\n", nil)
	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}
	if client.sequence != 1 {
		t.Fatalf("client.sequence = %d, want 1 (first prompt creates the session)", client.sequence)
	}
	if len(client.inputs) != 1 || string(client.inputs[0].Input.Raw) != `"hello"` {
		t.Fatalf("inputs = %#v, want the first prompt submitted", client.inputs)
	}
	_ = stdout
}

func TestCLINewStaysDraft(t *testing.T) {
	client := &fakeCLICore{}
	stdout, stderr := runCLIDraft(t, client, "/new\n/exit\n", nil)
	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}
	if client.sequence != 0 {
		t.Fatalf("client.sequence = %d, want 0 (/new must not persist a session)", client.sequence)
	}
	if !strings.Contains(stdout, "New session") {
		t.Fatalf("stdout = %q, want draft notice", stdout)
	}
}

func TestCLIDraftRejectsSessionCommands(t *testing.T) {
	client := &fakeCLICore{}
	_, stderr := runCLIDraft(t, client, "/rewind\n/fork\n/export\n/exit\n", nil)
	if strings.Count(stderr, "No session yet. Send a message first.") != 3 {
		t.Fatalf("stderr = %q, want three draft-session notices", stderr)
	}
	if client.sequence != 0 {
		t.Fatalf("client.sequence = %d, want 0", client.sequence)
	}
}

func TestCLIStatusOnDraftReportsPendingSession(t *testing.T) {
	client := &fakeCLICore{}
	stdout, stderr := runCLIDraft(t, client, "/status\n/exit\n", nil)
	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}
	if !strings.Contains(stdout, "(pending — created with your first message)") {
		t.Fatalf("stdout = %q, want the pending session label", stdout)
	}
	if client.sequence != 0 {
		t.Fatalf("client.sequence = %d, want 0", client.sequence)
	}
}

func TestCLIStatusAndModel(t *testing.T) {
	client := &fakeCLICore{}
	stdout, stderr := runCLI(t, client, "/status\n/model\n/model fast\n/status\n/exit\n", nil)
	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}
	if !strings.Contains(stdout, "Session ID:") || !strings.Contains(stdout, "Workspace:") {
		t.Fatalf("stdout = %q, want status details", stdout)
	}
	if !strings.Contains(stdout, "Available model profiles:") || !strings.Contains(stdout, "mock-model") {
		t.Fatalf("stdout = %q, want model profiles list", stdout)
	}
	if !strings.Contains(stdout, "Model · mock-model") {
		t.Fatalf("stdout = %q, want model switched message", stdout)
	}
}

func TestCLIModelProfilePreservesSessionSettings(t *testing.T) {
	window := int64(1_000_000)
	reserve := int64(32_000)
	autoCompact := true
	threshold := 0.82
	client := &fakeCLICore{latest: core.Session{ID: "session-1", Settings: core.SessionSettings{
		ModelProfile: "primary", ReasoningEffort: "high",
		ContextWindow: &window, ReserveOutputTokens: &reserve, AutoCompact: &autoCompact, AutoCompactThreshold: &threshold,
	}}}
	var stdout, stderr bytes.Buffer
	handleCoreCLIModel(client, "session-1", "/model fast", &stdout, &stderr)
	if got := client.latest.Settings; got.ModelProfile != "fast" || got.ReasoningEffort != "high" || got.ContextWindow == nil || *got.ContextWindow != window || got.ReserveOutputTokens == nil || *got.ReserveOutputTokens != reserve || got.AutoCompact == nil || !*got.AutoCompact || got.AutoCompactThreshold == nil || *got.AutoCompactThreshold != threshold {
		t.Fatalf("model switch replaced unrelated session settings: %+v", got)
	}
	if stderr.Len() != 0 || !strings.Contains(stdout.String(), "Model · mock-model") {
		t.Fatalf("stdout=%q stderr=%q, want successful model switch", stdout.String(), stderr.String())
	}
}

func TestCLIStartupRejectsUnknownModelProfile(t *testing.T) {
	client := &fakeCLICore{}
	var stdout, stderr bytes.Buffer
	err := runCoreChatLoopWithOptions(client, bufio.NewReader(strings.NewReader("/exit\n")), &stdout, &stderr, nil, LaunchOptions{ModelProfile: "missing"})
	if err == nil || !strings.Contains(err.Error(), `unknown model profile "missing"`) {
		t.Fatalf("runCoreChatLoopWithOptions error = %v, want unknown model profile error", err)
	}
	if client.responses != 0 {
		t.Fatalf("responses = %d, want no task started", client.responses)
	}
}

func TestCLIPlanMode(t *testing.T) {
	client := &fakeCLICore{}
	stdout, stderr := runCLI(t, client, "/plan\n/permissions workspace\n/plan\n/exit\n", nil)
	if !strings.Contains(stdout, "Plan mode on") {
		t.Fatalf("stdout = %q, want Plan mode enter message", stdout)
	}
	if stderr != "" || client.PermissionMode() != core.PermissionWorkspace {
		t.Fatalf("stderr = %q, permission = %q, want workspace", stderr, client.PermissionMode())
	}
	if !strings.Contains(stdout, "Plan mode off") {
		t.Fatalf("stdout = %q, want Plan mode exit message", stdout)
	}
}

func TestCLIPlanModeDoesNotChangePermissions(t *testing.T) {
	client := &fakeCLICore{mode: core.PermissionWorkspace, permissionErr: errors.New("permission store unavailable")}
	var stdout, stderr bytes.Buffer
	err := runCoreChatLoopWithOptions(client, bufio.NewReader(strings.NewReader("/plan\n/status\n/exit\n")), &stdout, &stderr, nil, LaunchOptions{PermissionMode: core.PermissionWorkspace})
	if err != nil {
		t.Fatalf("runCoreChatLoopWithOptions: %v", err)
	}
	if client.PermissionMode() != core.PermissionWorkspace {
		t.Fatalf("permission mode changed after rejected Plan transition: %s", client.PermissionMode())
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q", stderr.String())
	}
	if !strings.Contains(stdout.String(), "Permissions: workspace (Plan mode: true)") {
		t.Fatalf("stdout = %q, want original permissions in Plan mode", stdout.String())
	}
}

func TestCLISessionsAndResume(t *testing.T) {
	client := &fakeCLICore{sessions: []core.Session{
		{ID: "session-1", Title: "Current session"},
		{ID: "session-2", Title: "Restored session"},
	}}
	stdout, stderr := runCLI(t, client, "/resume\n/resume session-1\n/resume session-2\n/resume non-existent\n/exit\n", nil)
	if !strings.Contains(stdout, "Recent sessions:") {
		t.Fatalf("stdout = %q, want recent sessions list", stdout)
	}
	if !strings.Contains(stdout, "Already in session session-1.") {
		t.Fatalf("stdout = %q, want already in session", stdout)
	}
	if !strings.Contains(stderr, "No session found matching prefix") {
		t.Fatalf("stderr = %q, want no session found", stderr)
	}
	if !strings.Contains(stdout, "Resumed session session-2.") || client.runtime == nil || client.runtime.sessionID != "session-2" {
		t.Fatalf("stdout=%q runtime=%v, want session-2 restored", stdout, client.runtime)
	}
	if client.responses != 0 || len(client.inputs) != 0 {
		t.Fatalf("restoring a session started a model turn: responses=%d inputs=%#v", client.responses, client.inputs)
	}
}

func TestCLITitleAndRewind(t *testing.T) {
	client := &fakeCLICore{initialHistory: json.RawMessage(`[{"type":"message","role":"user","content":"a"},{"type":"message","role":"user","content":"b"}]`)}
	stdout, stderr := runCLI(t, client, "/title My Work\n/title\n/rewind 2\n/exit\n", nil)
	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}
	if !strings.Contains(stdout, `Title · "My Work"`) {
		t.Fatalf("stdout = %q, want title set confirmation", stdout)
	}
	if !strings.Contains(stdout, "Current session title: My Work") {
		t.Fatalf("stdout = %q, want title inspection", stdout)
	}
	if !strings.Contains(stdout, "Rewound 2 turn(s).") {
		t.Fatalf("stdout = %q, want rewind confirmation", stdout)
	}
}

func TestCLIMCPCommands(t *testing.T) {
	client := &fakeCLICore{}
	stdout, stderr := runCLI(t, client, "/mcp\n/mcp enable test-mcp\n/mcp disable test-mcp\n/mcp auth test-mcp\n/exit\n", nil)
	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}
	if !strings.Contains(stdout, "MCP Servers:") || !strings.Contains(stdout, "test-mcp") {
		t.Fatalf("stdout = %q, want mcp list", stdout)
	}
	if !strings.Contains(stdout, `MCP · "test-mcp" enabled`) {
		t.Fatalf("stdout = %q, want mcp enable confirmation", stdout)
	}
	if !strings.Contains(stdout, `MCP · "test-mcp" disabled`) {
		t.Fatalf("stdout = %q, want mcp disable confirmation", stdout)
	}
	if !strings.Contains(stdout, `MCP · "test-mcp" authorized`) {
		t.Fatalf("stdout = %q, want mcp auth confirmation", stdout)
	}
}

func TestCLIClearAndFork(t *testing.T) {
	client := &fakeCLICore{}
	stdout, stderr := runCLI(t, client, "/clear\n/fork\n/exit\n", nil)
	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}
	if !strings.Contains(stdout, "\033[H\033[2J") {
		t.Fatalf("stdout does not contain clear escape sequence")
	}
	if !strings.Contains(stdout, "Forked · session-2") {
		t.Fatalf("stdout = %q, want forked session confirmation", stdout)
	}
}

func TestCLISessionsFilter(t *testing.T) {
	client := &fakeCLICore{
		sessions: []core.Session{
			{ID: "sess-abc-1", Title: "Fix parser bug"},
			{ID: "sess-def-2", Title: "Add unit tests"},
			{ID: "sess-ghi-3", Title: "Fix lexer bug"},
		},
	}

	// 1. Filter with "bug"
	stdout, stderr := runCLI(t, client, "/sessions bug\n/exit\n", nil)
	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}
	if !strings.Contains(stdout, "Matching sessions (2 found for \"bug\"):") {
		t.Fatalf("stdout = %q, want 2 matching sessions", stdout)
	}
	if !strings.Contains(stdout, "Fix parser bug") || !strings.Contains(stdout, "Fix lexer bug") {
		t.Fatalf("stdout = %q, want bug sessions", stdout)
	}
	if strings.Contains(stdout, "Add unit tests") {
		t.Fatalf("stdout = %q, did not want unit tests session", stdout)
	}

	// 2. Filter with no match
	stdout2, _ := runCLI(t, client, "/sessions non-existent\n/exit\n", nil)
	if !strings.Contains(stdout2, `No sessions matching "non-existent".`) {
		t.Fatalf("stdout2 = %q, want no sessions matching", stdout2)
	}
}

func TestCLIExport(t *testing.T) {
	tmpDir := t.TempDir()
	exportFile := filepath.Join(tmpDir, "exported.md")

	client := &fakeCLICore{
		initialTitle: "CLI Export Test",
		initialHistory: json.RawMessage(`[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"hello cli"}]},
			{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello user"}]}
		]`),
	}

	stdout, stderr := runCLI(t, client, fmt.Sprintf("/export %s\n/exit\n", exportFile), nil)
	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}
	if !strings.Contains(stdout, "Exported session transcript to") {
		t.Fatalf("stdout = %q, want export confirmation", stdout)
	}

	content, err := os.ReadFile(exportFile)
	if err != nil {
		t.Fatalf("failed to read exported file: %v", err)
	}
	contentStr := string(content)
	if !strings.Contains(contentStr, "# Session Transcript: CLI Export Test") {
		t.Errorf("expected title in exported file, got: %s", contentStr)
	}
	if !strings.Contains(contentStr, "hello cli") || !strings.Contains(contentStr, "hello user") {
		t.Errorf("expected conversation in exported file, got: %s", contentStr)
	}
}

func TestCLIContext(t *testing.T) {
	client := &fakeCLICore{
		latest: core.Session{
			ID:    "sess-ctx-1",
			Title: "Context CLI Test",
		},
	}

	stdout, stderr := runCLI(t, client, "/context\n/exit\n", nil)
	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}
	for _, want := range []string{"Context Status & Diagnostics", "Workspace & Permissions:", "Session & Model:", "Capabilities & Tools:"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout = %q, missing %q", stdout, want)
		}
	}

	window := int64(1_000_000)
	client.latest = core.Session{
		ID: "sess-ctx-1", Title: "Context CLI Test", Settings: core.SessionSettings{ModelProfile: "primary"},
		SessionUsage:  core.UsageTotals{Input: 900, CacheInput: 900, Cached: 300, Output: 120, Requests: 2},
		UsageRequests: []core.UsageRecord{{Purpose: core.UsagePurposeMain, ModelProfile: "primary", AgentID: "lead", ContextWindow: window, Usage: core.Usage{InputTokens: 540, InputTokensDetails: core.TokenInputDetails{CachedTokens: 200}}}},
	}
	var diagnostics bytes.Buffer
	handleCoreCLIContext(client, "sess-ctx-1", "Context CLI Test", false, &diagnostics)
	for _, want := range []string{"Configured:  1.0M tokens", "Last prompt: 540 input tokens (200 cached, 340 uncached; 37.0% hit)", "Input:       900 (cached: 300)"} {
		if !strings.Contains(diagnostics.String(), want) {
			t.Errorf("context diagnostics %q missing %q", diagnostics.String(), want)
		}
	}
	client.latest.UsageRequests[0].Usage.InputTokensDetails = core.TokenInputDetails{}
	client.latest.SessionUsage.CacheInput = 360
	diagnostics.Reset()
	handleCoreCLIContext(client, "sess-ctx-1", "Context CLI Test", false, &diagnostics)
	if !strings.Contains(diagnostics.String(), "cache unavailable") || !strings.Contains(diagnostics.String(), "cached: unknown") {
		t.Fatal("missing counters must not turn into zero hits")
	}
	client.latest.UsageRequests[0].Usage.InputTokensDetails.CacheReported = true
	diagnostics.Reset()
	handleCoreCLIContext(client, "sess-ctx-1", "Context CLI Test", false, &diagnostics)
	if !strings.Contains(diagnostics.String(), "540 uncached; 0.0% hit") {
		t.Fatal("reported zero is a cache miss")
	}

}

func TestCLIReviewCreatesIndependentSession(t *testing.T) {
	workspace := t.TempDir()
	runCLITestGit(t, workspace, "init")
	runCLITestGit(t, workspace, "config", "user.email", "cli-review@example.invalid")
	runCLITestGit(t, workspace, "config", "user.name", "CLI Review Test")
	file := filepath.Join(workspace, "reviewed.txt")
	if err := os.WriteFile(file, []byte("before\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runCLITestGit(t, workspace, "add", "reviewed.txt")
	runCLITestGit(t, workspace, "commit", "-m", "initial")
	if err := os.WriteFile(file, []byte("after\n"), 0644); err != nil {
		t.Fatal(err)
	}

	p := &goalCLIProvider{}
	client, err := core.New(core.Config{Workspace: workspace, ModelConfig: &publicmodel.Config{Providers: map[string]publicmodel.ProviderConfig{"host": {Protocol: publicmodel.ProtocolResponses}}, Profiles: map[string]publicmodel.ModelProfile{"main": {Provider: "host", Model: "test"}}, DefaultProfile: "main"}, ModelProviders: map[string]publicmodel.Provider{"host": p}})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Shutdown(context.Background())
	var stdout, stderr bytes.Buffer
	if err := runCoreChatLoop(coreCLIApplication{Core: client}, bufio.NewReader(strings.NewReader("/review\n/back\n/exit\n")), &stdout, &stderr, nil); err != nil {
		t.Fatal(err)
	}
	sessions, err := client.ListSessions(t.Context(), 10, false)
	if err != nil || len(sessions) != 1 || sessions[0].Analysis == nil || sessions[0].Settings.PermissionMode != string(core.PermissionReadOnly) || sessions[0].Analysis.SourceSessionID != "" {
		t.Fatalf("unexpected review sessions %d: %v, stderr %s", len(sessions), err, stderr.String())
	}
	if !strings.Contains(string(sessions[0].History), "reviewed.txt") || !strings.Contains(string(sessions[0].History), "after") {
		t.Fatal("missing changed file materials")
	}
	if !strings.Contains(stdout.String(), "First round progress") || !strings.Contains(stdout.String(), "Returned without") || p.calls.Load() != 1 {
		t.Fatal(stdout.String(), stderr.String())
	}
}

func runCLITestGit(t *testing.T, workspace string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = workspace
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
}

func TestCLIMemoryCommands(t *testing.T) {
	client := &fakeCLICore{}

	stdout, _ := runCLI(t, client, "/memory\n/exit\n", nil)
	if !strings.Contains(stdout, "Engram MCP is not configured, so automatic memory is off.") {
		t.Fatalf("stdout = %q, want missing Engram notice", stdout)
	}

	stdout, _ = runCLI(t, client, "/memory list\n/exit\n", nil)
	if !strings.Contains(stdout, "Engram MCP is not configured, so automatic memory is off.") {
		t.Fatalf("stdout = %q, want missing Engram notice", stdout)
	}
}

func TestCLIPsAndStopCommands(t *testing.T) {
	client := &fakeCLICore{}

	// 1. Initially empty
	stdout, _ := runCLI(t, client, "/ps\n/exit\n", nil)
	if !strings.Contains(stdout, "No session commands") {
		t.Fatalf("stdout = %q, want empty processes message", stdout)
	}

	// 2. Add two background commands to runtime
	now := time.Now()
	exitZero := 0
	client.runtime = &fakeCLIRuntime{
		client: client,
		commands: []core.CommandInfo{
			{
				ID:        "cmd-1001-dev",
				Command:   "npm run dev",
				Status:    core.CommandRunning,
				StartedAt: now.Add(-30 * time.Second),
			},
			{
				ID:         "cmd-1002-test",
				Command:    "go test ./...",
				Status:     core.CommandSucceeded,
				StartedAt:  now.Add(-60 * time.Second),
				FinishedAt: now.Add(-55 * time.Second),
				ExitCode:   &exitZero,
			},
		},
		outputs: map[string]string{
			"cmd-1001-dev": "VITE v5.0.0 ready in 350 ms\nLocal: http://localhost:5173/\nNetwork: use --host to expose",
		},
	}

	// 3. /ps lists both commands
	stdout, _ = runCLI(t, client, "/ps\n/exit\n", nil)
	if !strings.Contains(stdout, "Session Commands (2):") || !strings.Contains(stdout, "npm run dev") || !strings.Contains(stdout, "go test ./...") {
		t.Fatalf("stdout = %q, want list of 2 processes", stdout)
	}

	// 4. /logs for cmd-1001-dev
	stdout, _ = runCLI(t, client, "/logs cmd-1001\n/exit\n", nil)
	if !strings.Contains(stdout, "Logs for [cmd-1001]") || !strings.Contains(stdout, "http://localhost:5173/") {
		t.Fatalf("stdout = %q, want logs for process", stdout)
	}

	for _, invalid := range []string{"/stop cmd-1001", "/stop all", "/stop-cmd all extra", "/cancel-queue wrong"} {
		_, errOut := runCLI(t, client, invalid+"\n/exit\n", nil)
		if !strings.Contains(errOut, "Usage:") || client.runtime.commands[0].Status != core.CommandRunning {
			t.Fatalf("invalid control %s: %s", invalid, errOut)
		}
	}
	// 5. /stop-cmd for specific ID prefix
	stdout, _ = runCLI(t, client, "/stop-cmd cmd-1001\n/exit\n", nil)
	if !strings.Contains(stdout, "Stopped 1 of 1 active commands") {
		t.Fatalf("stdout = %q, want stop confirmation", stdout)
	}

	// 6. /stop-cmd all when 0 active processes
	stdout, _ = runCLI(t, client, "/stop-cmd all\n/exit\n", nil)
	if !strings.Contains(stdout, "No active processes") {
		t.Fatalf("stdout = %q, want no active processes message", stdout)
	}
}

func TestCLIDropCommand(t *testing.T) {
	client := &fakeCLICore{
		sessions: []core.Session{
			{ID: "sess-101-frontend", Title: "Frontend Feature"},
			{ID: "sess-102-backend", Title: "Backend Bugfix"},
			{ID: "sess-103-database", Title: "Database Migration"},
		},
	}

	// 1. Usage error when no ID provided
	_, stderr := runCLI(t, client, "/drop\n/exit\n", nil)
	if !strings.Contains(stderr, "usage: /drop [id|prefix]") {
		t.Fatalf("stderr = %q, want usage error", stderr)
	}

	// 2. Prevent deleting active session
	_, stderr = runCLI(t, client, "/resume sess-101\n/drop sess-101\n/exit\n", nil)
	if !strings.Contains(stderr, "Cannot delete currently active session") {
		t.Fatalf("stderr = %q, want active session guard error", stderr)
	}

	// 3. Delete other session via unique prefix
	stdout, stderr := runCLI(t, client, "/resume sess-101\n/drop sess-102\n/exit\n", nil)
	if stderr != "" {
		t.Fatalf("unexpected stderr: %s", stderr)
	}
	if !strings.Contains(stdout, "Deleted session sess-102-backend.") {
		t.Fatalf("stdout = %q, want deleted confirmation", stdout)
	}
	for _, s := range client.sessions {
		if s.ID == "sess-102-backend" {
			t.Fatalf("expected sess-102-backend to be removed from sessions")
		}
	}

	// 4. Removed aliases are no longer commands, so they are submitted as prompts
	// instead of deleting anything.
	before := len(client.inputs)
	stdout, stderr = runCLI(t, client, "/delete sess-103\n/exit\n", nil)
	if stderr != "" {
		t.Fatalf("stderr = %q, want the removed alias submitted as a prompt", stderr)
	}
	if len(client.inputs) != before+1 || string(client.inputs[len(client.inputs)-1].Input.Raw) != `"/delete sess-103"` {
		t.Fatalf("inputs = %#v, want the removed alias submitted as a prompt", client.inputs)
	}
	if strings.Contains(stdout, "Deleted session sess-103-database.") {
		t.Fatalf("stdout = %q, removed alias unexpectedly deleted a session", stdout)
	}
}

func TestCLIDetailCommand(t *testing.T) {
	// 1. Session without any tool executions
	clientEmpty := &fakeCLICore{
		latest: core.Session{
			ID:    "sess-empty",
			Title: "Empty Tool Session",
		},
	}
	stdout, stderr := runCLI(t, clientEmpty, "/detail\n/exit\n", nil)
	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}
	if !strings.Contains(stdout, "No tool executions") {
		t.Fatalf("stdout = %q, want 'No tool executions found'", stdout)
	}

	// 2. Session with tool calls in history
	clientWithTools := &fakeCLICore{
		initialTitle: "Tool Detail Session",
		initialHistory: json.RawMessage(`[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"list and check"}]},
			{"type":"function_call","call_id":"c1","name":"read_file","arguments":"{\"path\":\".\"}"},
			{"type":"function_call_output","call_id":"c1","output":"main.go\ngo.mod\nREADME.md"},
			{"type":"function_call","call_id":"c2","name":"run_command","arguments":"{\"command\":\"git status\"}"},
			{"type":"function_call_output","call_id":"c2","output":"On branch main\nChanges not staged for commit:\n  modified: app.go"}
		]`),
	}

	// /detail with no args defaults to latest tool (tool 2)
	stdout, stderr = runCLI(t, clientWithTools, "/detail\n/exit\n", nil)
	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}
	if !strings.Contains(stdout, "--- Tool 2 of 2: run_command") {
		t.Fatalf("stdout = %q, want tool 2 header", stdout)
	}
	if !strings.Contains(stdout, "On branch main") || !strings.Contains(stdout, "modified: app.go") {
		t.Fatalf("stdout = %q, want git status output", stdout)
	}
	if !strings.Contains(stdout, "Showing latest tool 2 of 2") {
		t.Fatalf("stdout = %q, want navigation hint", stdout)
	}

	// /detail 1 inspects the first tool (read_file)
	stdout, stderr = runCLI(t, clientWithTools, "/detail 1\n/exit\n", nil)
	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}
	if !strings.Contains(stdout, "--- Tool 1 of 2: read_file") {
		t.Fatalf("stdout = %q, want tool 1 header", stdout)
	}
	if !strings.Contains(stdout, "main.go") || !strings.Contains(stdout, "README.md") {
		t.Fatalf("stdout = %q, want read_file output", stdout)
	}

	// /detail out of range
	_, stderr = runCLI(t, clientWithTools, "/detail 99\n/exit\n", nil)
	if !strings.Contains(stderr, "error: tool index 99 out of range (1-2)") {
		t.Fatalf("stderr = %q, want out of range error", stderr)
	}
}

func TestCLIEffortAndAgentsCommands(t *testing.T) {
	client := &fakeCLICore{
		initialSettings: core.SessionSettings{ReasoningEffort: "low"},
		initialAgentUsage: map[string]core.UsageTotals{
			"lead":     {Requests: 5, Input: 1000, Output: 200},
			"worker-1": {Requests: 2, Input: 400, Output: 80},
		},
	}

	// 1. /effort views current effort
	stdout, stderr := runCLI(t, client, "/effort\n/exit\n", nil)
	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}
	if !strings.Contains(stdout, "Current reasoning effort: low") || !strings.Contains(stdout, "Available levels:") {
		t.Fatalf("stdout = %q, want current effort", stdout)
	}

	// 2. /effort high sets effort
	stdout, stderr = runCLI(t, client, "/effort high\n/exit\n", nil)
	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}
	if !strings.Contains(stdout, "Effort · high") {
		t.Fatalf("stdout = %q, want effort set confirmation", stdout)
	}

	// 3. /effort with invalid level
	_, stderr = runCLI(t, client, "/effort invalid-level\n/exit\n", nil)
	if !strings.Contains(stderr, "Invalid reasoning effort \"invalid-level\"") {
		t.Fatalf("stderr = %q, want invalid effort error", stderr)
	}

	// 4. /agents lists all agents in session
	stdout, stderr = runCLI(t, client, "/agents\n/exit\n", nil)
	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}
	if !strings.Contains(stdout, "Session Agents") || !strings.Contains(stdout, "Main Agent") || !strings.Contains(stdout, "worker-1") {
		t.Fatalf("stdout = %q, want agents list", stdout)
	}

	// 5. /agents for specific worker
	stdout, stderr = runCLI(t, client, "/agents worker-1\n/exit\n", nil)
	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}
	if !strings.Contains(stdout, "Agent [worker-1]:") || !strings.Contains(stdout, "Requests:  2") {
		t.Fatalf("stdout = %q, want worker-1 stats", stdout)
	}
}

func TestCLIExportHTMLAndJSONL(t *testing.T) {
	tmpDir := t.TempDir()
	client := &fakeCLICore{
		workspace:    tmpDir,
		initialTitle: "Export Test",
		initialHistory: json.RawMessage(`[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]},
			{"type":"message","role":"assistant","content":[{"type":"output_text","text":"world"}]}
		]`),
	}

	htmlFile := filepath.Join(tmpDir, "transcript.html")
	jsonlFile := filepath.Join(tmpDir, "transcript.jsonl")

	stdout, stderr := runCLI(t, client, fmt.Sprintf("/export html %s\n/export jsonl %s\n/exit\n", htmlFile, jsonlFile), nil)
	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}
	if !strings.Contains(stdout, "Exported session transcript to") {
		t.Fatalf("stdout = %q, want export confirmation", stdout)
	}

	// Verify HTML file was written and contains HTML tags
	htmlBytes, err := os.ReadFile(htmlFile)
	if err != nil {
		t.Fatalf("read HTML file: %v", err)
	}
	if !strings.Contains(string(htmlBytes), "<!DOCTYPE html>") || !strings.Contains(string(htmlBytes), "Export Test") {
		t.Fatalf("html content = %s, want valid HTML with title", string(htmlBytes))
	}

	// Verify JSONL file was written
	jsonlBytes, err := os.ReadFile(jsonlFile)
	if err != nil {
		t.Fatalf("read JSONL file: %v", err)
	}
	if !strings.Contains(string(jsonlBytes), `"type":"message"`) {
		t.Fatalf("jsonl content = %s, want JSON lines", string(jsonlBytes))
	}
}

func TestCLIRewindPreview(t *testing.T) {
	client := &fakeCLICore{
		initialTitle: "Rewind Preview Test",
		initialHistory: json.RawMessage(`[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"first turn"}]},
			{"type":"message","role":"assistant","content":[{"type":"output_text","text":"resp 1"}]},
			{"type":"message","role":"user","content":[{"type":"input_text","text":"second turn"}]},
			{"type":"message","role":"assistant","content":[{"type":"output_text","text":"resp 2"}]}
		]`),
	}

	// /rewind preview 1 shows preview without executing rewind
	stdout, stderr := runCLI(t, client, "/rewind preview 1\n/exit\n", nil)
	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}
	if !strings.Contains(stdout, "Rewind preview (would remove 1 turn(s)):") || !strings.Contains(stdout, "second turn") {
		t.Fatalf("stdout = %q, want rewind preview", stdout)
	}
	if !strings.Contains(stdout, "Run '/rewind 1' to execute.") {
		t.Fatalf("stdout = %q, want execute instruction", stdout)
	}
}

// TestCLITUISpecificCommandsFriendlyGuide keeps the frontend split honest: every
// command the registry lists only for the TUI is refused with the same wording,
// so a new TUI-only command cannot fall through and become a prompt.
func TestCLITUISpecificCommandsFriendlyGuide(t *testing.T) {
	client := &fakeCLICore{}
	_, stderr := runCLI(t, client, "/theme dark\n/shortcuts\n/thought\n/exit\n", nil)
	for _, name := range []string{"/theme", "/shortcuts", "/thought"} {
		want := "`" + name + "` is only available in the full-screen TUI"
		if !strings.Contains(stderr, want) {
			t.Fatalf("stderr = %q, want the registry notice for %s", stderr, name)
		}
	}
	if len(client.inputs) != 0 {
		t.Fatalf("inputs = %#v, want no prompt submitted for TUI-only commands", client.inputs)
	}
}

func TestCLIFileMentionExpansion(t *testing.T) {
	tmpDir := t.TempDir()
	targetFile := filepath.Join(tmpDir, "example.txt")
	if err := os.WriteFile(targetFile, []byte("file content for expansion"), 0644); err != nil {
		t.Fatal(err)
	}

	client := &fakeCLICore{
		workspace: tmpDir,
	}

	_, _ = runCLI(t, client, "please inspect @example.txt\n/exit\n", nil)
	if len(client.inputs) == 0 {
		t.Fatalf("expected at least 1 turn request")
	}
	submittedInput := string(client.inputs[0].Input.Raw)
	if !strings.Contains(submittedInput, "file content for expansion") {
		t.Fatalf("submitted input = %q, want expanded file content", submittedInput)
	}
}

func TestPrintCoreTaskResultSanitizesTerminalControls(t *testing.T) {
	var stdout, stderr bytes.Buffer
	response := json.RawMessage(`{"output":[{"type":"message","content":[{"type":"output_text","text":"before\u001b]52;c;clipboard\u000731m after"}]}]}`)
	if err := printCoreTaskResult(&stdout, &stderr, response, nil, false); err != nil {
		t.Fatalf("printCoreTaskResult: %v", err)
	}
	if strings.Contains(stdout.String(), "\x1b]52") || strings.ContainsRune(stdout.String(), '\a') || strings.ContainsRune(stdout.String(), '\u009b') {
		t.Fatalf("stdout retained terminal control sequence: %q", stdout.String())
	}
	if !strings.Contains(stdout.String(), "before") || !strings.Contains(stdout.String(), "after") {
		t.Fatalf("stdout lost printable text: %q", stdout.String())
	}
}

func TestCoreCLILogsSanitizeProcessOutput(t *testing.T) {
	runtime := newFakeCLIRuntime(&fakeCLICore{}, "session-1", nil)
	runtime.commands = []core.CommandInfo{{ID: "command-1", Command: "run command"}}
	runtime.outputs["command-1"] = "before\x1b]52;c;clipboard\a\u009b31m after\rrewritten"
	var stdout, stderr bytes.Buffer

	handleCoreCLILogs(runtime, "/logs command-1", &stdout, &stderr)
	if strings.Contains(stdout.String(), "\x1b]52") || strings.ContainsRune(stdout.String(), '\a') || strings.ContainsRune(stdout.String(), '\u009b') {
		t.Fatalf("stdout retained terminal control sequence: %q", stdout.String())
	}
	if strings.ContainsRune(stdout.String(), '\r') {
		t.Fatalf("carriage return was retained: %q", stdout.String())
	}
	if !strings.Contains(stdout.String(), "before") || !strings.Contains(stdout.String(), "after") {
		t.Fatalf("stdout lost printable process output: %q", stdout.String())
	}
}

func TestCLIPlanModeReachesSubmittedTurn(t *testing.T) {
	for _, startup := range []bool{false, true} {
		t.Run(fmt.Sprint(startup), func(t *testing.T) {
			client := &fakeCLICore{mode: core.PermissionWorkspace}
			input := "/plan\nplan this task\n/plan\nimplement this task\n/exit\n"
			if startup {
				input = "plan this task\n/plan\nimplement this task\n/exit\n"
			}
			var stdout, stderr bytes.Buffer
			err := runCoreChatLoopWithOptions(client, bufio.NewReader(strings.NewReader(input)), &stdout, &stderr, nil, LaunchOptions{PermissionMode: core.PermissionWorkspace, PlanMode: startup})
			if err != nil {
				t.Fatal(err)
			}
			if len(client.inputs) != 2 || !workflowplan.IsActive(client.inputs[0].Extensions) || workflowplan.IsActive(client.inputs[1].Extensions) {
				t.Fatalf("requests=%+v", client.inputs)
			}
			if client.PermissionMode() != core.PermissionWorkspace {
				t.Fatalf("restored permissions=%s", client.PermissionMode())
			}
		})
	}
}

func TestApprovalWaitHonorsCancellationWithoutKeyboardInput(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := resolveCLIApprovalKeys(ctx, &fakeCLIRuntime{}, core.ApprovalRequest{ID: "pending"}, "", make(chan cliInputEvent), io.Discard); !errors.Is(err, context.Canceled) {
		t.Fatalf("error=%v", err)
	}
}

func TestCLISessionPermissionSelection(t *testing.T) {
	client := &fakeCLICore{initialSettings: core.SessionSettings{PermissionMode: "read-only"}}
	s, err := client.CreateSession(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, stderr := runCLIWithOptions(t, client, "hello\n/exit\n", nil, LaunchOptions{SessionID: s.ID, PermissionMode: core.PermissionFullAccess})
	if stderr != "" || client.latest.Settings.PermissionMode != "read-only" || client.inputs[0].PermissionMode != core.PermissionFullAccess {
		t.Fatal("launch override", stderr)
	}
	_, stderr = runCLI(t, client, "hello\n/permissions workspace\nhello\n/exit\n", nil)
	if stderr != "" || client.latest.Settings.PermissionMode != "workspace" || client.inputs[1].PermissionMode != core.PermissionReadOnly || client.inputs[2].PermissionMode != core.PermissionWorkspace {
		t.Fatal("session permissions", stderr)
	}
	draft := &fakeCLICore{}
	_, stderr = runCLIDraft(t, draft, "/permissions full-access\nhello\n/new\nhello\n/exit\n", nil)
	if stderr != "" || draft.inputs[0].PermissionMode != core.PermissionFullAccess || draft.inputs[1].PermissionMode != core.PermissionWorkspace {
		t.Fatal("draft permissions", stderr)
	}
}

func TestCLIRewindListAndAbsoluteTarget(t *testing.T) {
	client := &fakeCLICore{initialHistory: json.RawMessage(`[{"type":"message","role":"user","content":"first"},{"type":"message","role":"user","content":"第二轮"},{"type":"message","role":"user","content":"last"}]`)}
	out, stderr := runCLI(t, client, "/rewind\n/rewind to 2\n/exit\n", nil)
	if stderr != "" || !strings.Contains(out, "#2  第二轮") || client.rewindCount != 2 || client.rewindDigest == "" {
		t.Fatalf("out=%q stderr=%q removed=%d", out, stderr, client.rewindCount)
	}
	var preview rewind.Preview
	var stdout, errs bytes.Buffer
	client.rewindCount = 0
	handleCoreCLIRewind(client, client.latest.ID, "/rewind preview 1", &preview, &stdout, &errs)
	client.latest.History = json.RawMessage(`[{"type":"message","role":"user","content":"changed"}]`)
	handleCoreCLIRewind(client, client.latest.ID, "/rewind 1", &preview, &stdout, &errs)
	if client.rewindCount != 0 || !strings.Contains(errs.String(), "history changed") {
		t.Fatal("stale preview executed", errs.String())
	}
}

func TestCLINewKeepsModelAndEffortWithoutPermissions(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	client := &fakeCLICore{}
	_, stderr := runCLI(t, client, "/model fast\n/effort low\n/permissions full-access\n/new\n/new\nhello\n/exit\n", nil)
	if stderr != "" {
		t.Fatal(stderr)
	}
	s := client.latest.Settings
	if client.sequence != 2 || s.ModelProfile != "fast" || s.ReasoningEffort != "low" || s.PermissionMode != "" || len(s.Extensions) != 0 {
		t.Fatalf("sessions=%d settings=%+v", client.sequence, s)
	}
}

func TestCLIWorkspaceModelDefaultsAcrossLaunches(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	store, err := settings.Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	launch := func(workspace, model, commands string) core.SessionSettings {
		t.Helper()
		client := &fakeCLICore{workspace: workspace, initialSettings: core.SessionSettings{ModelProfile: "primary"}}
		_, stderr := runCLIWithOptions(t, client, commands+"\n/exit\n", nil, LaunchOptions{preferences: store, ModelProfile: model})
		if stderr != "" {
			t.Fatal(stderr)
		}
		return client.latest.Settings
	}
	launch("one", "", "hello\n/model fast\n/effort low\n/permissions full-access")
	if s := launch("one", "", "hello"); s.ModelProfile != "fast" || s.ReasoningEffort != "low" || s.PermissionMode != "" {
		t.Fatal(s)
	}
	if s := launch("two", "", "hello"); s.ModelProfile != "primary" || s.ReasoningEffort != settings.DefaultReasoningEffort {
		t.Fatal(s)
	}
	if s := launch("one", "primary", "hello"); s.ModelProfile != "primary" || s.ReasoningEffort != "low" {
		t.Fatal(s)
	}
	launch("one", "", "hello\n/effort auto")
	if s := launch("one", "", "hello"); s.ReasoningEffort != "" || s.ModelProfile != "fast" {
		t.Fatal("explicit Auto lost across launches", s)
	}
}

func (f *fakeCLICore) TaskChanges(_ context.Context, session, id, after string, _ int) (taskdiff.Page, error) {
	if id == "" && after == "" {
		return taskdiff.Page{ExecutionID: "pinned", Status: "completed", Files: []taskdiff.File{{Path: "one", Kind: "created"}}, Next: "one"}, nil
	}
	if id == "pinned" && after == "one" {
		return taskdiff.Page{ExecutionID: id, Files: []taskdiff.File{{Path: "two", Kind: "mixed", Omitted: "mixed"}}}, nil
	}
	return taskdiff.Page{}, errors.New("invalid continuation")
}

func TestTaskDiffCLI(t *testing.T) {
	var out, stderr bytes.Buffer
	handleTaskDiff(&fakeCLICore{}, "s", "/task-diff", &out, &stderr)
	if stderr.Len() > 0 || !strings.Contains(out.String(), "Mixed sources") || !strings.Contains(out.String(), "one +0/-0") || !strings.Contains(out.String(), "pinned") {
		t.Fatal(out.String(), stderr.String())
	}
}

func (f *fakeCLICore) ModifySessionSettings(ctx context.Context, id string, change func(*core.SessionSettings) error) (core.SessionSettings, error) {
	saved, err := f.GetSession(ctx, id)
	if err != nil {
		return core.SessionSettings{}, err
	}
	if err := change(&saved.Settings); err != nil {
		return core.SessionSettings{}, err
	}
	return saved.Settings, f.SetSessionSettings(ctx, id, saved.Settings)
}
