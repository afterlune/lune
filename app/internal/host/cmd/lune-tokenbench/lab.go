package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/afterlune/lune/app/extensions/sandbox/executor"
	"github.com/afterlune/lune/app/extensions/sandbox/sandbox"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/tools"
)

// The ordinary workspace policy permits host reads. A benchmark owns just
// its fixtures. The original tools still pin the workspace and authorize
// mutations. Keep the stream-read capability, without an interceptor.
type fixtureFile struct {
	tool.Tool
	tool.AuthorizableTool
	root string
}

func (f fixtureFile) PrepareAuthorization(ctx context.Context, raw json.RawMessage, mode string, restricted bool) (tool.AuthorizationPrep, error) {
	var args struct{ Path string }
	if err := json.Unmarshal(raw, &args); err != nil {
		return tool.AuthorizationPrep{}, err
	}
	path := args.Path
	if filepath.IsAbs(path) {
		relative, err := filepath.Rel(f.root, path)
		if err != nil {
			return tool.AuthorizationPrep{}, errors.New("outside fixture workspace")
		}
		path = relative
	}
	if !filepath.IsLocal(path) {
		return tool.AuthorizationPrep{}, errors.New("outside fixture workspace")
	}
	prep, err := f.AuthorizableTool.PrepareAuthorization(ctx, raw, mode, restricted)
	if prep.PathGrant != nil {
		return tool.AuthorizationPrep{}, errors.New("fixture files cannot request grants")
	}
	return prep, err
}

func (f fixtureFile) ValidStreamRead(raw json.RawMessage) bool {
	reader, ok := f.Tool.(tool.StreamReadableTool)
	return ok && reader.ValidStreamRead(raw)
}

func fixtureTools(set *tools.Toolset, workspace string, commands bool) ([]tool.Registration, error) {
	var available []tool.Registration
	for _, reg := range set.Registrations() {
		switch reg.Metadata.PermissionClass {
		case tool.PermissionWorkspaceRead, tool.PermissionWorkspaceWrite:
			auth, ok := reg.Tool.(tool.AuthorizableTool)
			if !ok {
				return nil, errors.New("benchmark file tool lacks path authorization")
			}
			reg.Tool = fixtureFile{Tool: reg.Tool, AuthorizableTool: auth, root: workspace}
		case tool.PermissionCommand:
			if !commands || reg.Tool.Definition().Name != "command" {
				continue
			}
		default:
			continue
		}
		available = append(available, reg)
	}
	return available, nil
}

type labRuntime struct {
	executor.SandboxedCommandExecutor
	goRoot string
}

func checkRuntime(ctx context.Context, helper string) (labRuntime, error) {
	if runtime.GOOS != "linux" || !sandbox.Diagnostics().BwrapAvailable {
		return labRuntime{}, errors.New("long tasks require Linux bubblewrap")
	}
	dir, err := os.MkdirTemp("", "lune-lab-check-")
	if err != nil {
		return labRuntime{}, err
	}
	defer os.RemoveAll(dir)
	cmd := exec.CommandContext(ctx, "go", "env", "GOROOT")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off")
	data, err := cmd.Output()
	if err != nil {
		return labRuntime{}, errors.New("cannot locate an offline Go toolchain")
	}
	root, err := filepath.EvalSymlinks(strings.TrimSpace(string(data)))
	if err != nil || !filepath.IsAbs(root) || root == "/" {
		return labRuntime{}, errors.New("invalid Go toolchain")
	}
	lab := labRuntime{SandboxedCommandExecutor: executor.SandboxedCommandExecutor{HelperPath: helper}, goRoot: root}
	e, err := lab.executor(dir, "probe")
	if err != nil {
		return labRuntime{}, err
	}
	r, err := e.run(ctx, true, `set -e
test ! -e /etc/passwd
test ! -e /run
test ! -e /opt
test "$(go env GOTELEMETRY)" = off
test "$(go env GOROOT)" = /toolchains/0
printf '%s' ready`)
	if err != nil || r.Output != "ready" || r.ExitCode == nil || *r.ExitCode != 0 {
		return labRuntime{}, errors.New("isolated Go probe failed; build lune-sandbox from this checkout and pass --sandbox-helper")
	}
	return lab, nil
}

type labExecutor struct {
	tests *testRuns
	labRuntime
	workspace, cache string
}

func (l labRuntime) executor(dir, name string) (labExecutor, error) {
	e := labExecutor{labRuntime: l, workspace: filepath.Join(dir, name), cache: filepath.Join(dir, name+"-cache")}
	for _, p := range []string{e.workspace, e.cache} {
		if err := os.Mkdir(p, 0700); err != nil {
			return labExecutor{}, err
		}
	}
	return e, nil
}

func (e labExecutor) Execute(ctx context.Context, req tool.CommandRequest) (tool.CommandResult, error) {
	p := &req.Sandbox
	if req.Workspace != e.workspace || p.Workspace != e.workspace || p.PermissionMode != "workspace" || p.Network || req.Background || req.Terminal != nil || len(p.Grants) != 0 {
		return tool.CommandResult{}, errors.New("only offline foreground commands in the fixture workspace are available")
	}
	p.HostReadOnly = false
	p.MinimalRuntime = true
	p.CommandToolchainPaths = []string{e.goRoot}
	p.CacheDir = e.cache
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if e.tests == nil || req.InvocationID == "" || !verificationCommand(req.Command) {
		return e.SandboxedCommandExecutor.Execute(ctx, req)
	}
	// Attribute the exact source revision, not shell output or a command
	// containing a test-like substring. The independent judge has its own sandbox.
	before := e.tests.revision(e.workspace)
	result, err := e.SandboxedCommandExecutor.Execute(ctx, req)
	status := testUnknown
	if before != "" && before == e.tests.revision(e.workspace) && result.ExitCode != nil && ctx.Err() == nil {
		if *result.ExitCode != 0 {
			status = testFailed
		} else if err == nil {
			status = testPassed
		}
	}
	e.tests.record(tool.CallIdentityFromContext(ctx).ExecutionID, req.InvocationID, before, status)
	return result, err
}

func (e labExecutor) run(ctx context.Context, readOnly bool, command string) (tool.CommandResult, error) {
	return e.Execute(ctx, tool.CommandRequest{Workspace: e.workspace, Command: command, Sandbox: tool.SandboxPolicy{PermissionMode: "workspace", Workspace: e.workspace, ReadOnlyWorkspace: readOnly}})
}

const commandCheck = "required test suite passed on the submitted revision in every turn"

// This is the fixture's explicit verification contract, never a permission rule.
// Shell pipelines, redirects and compound commands cannot attest to the test exit.
func verificationCommand(command string) bool {
	switch strings.TrimSpace(command) {
	case "go test ./...", "go test -count=1 ./...":
		return true
	}
	return false
}

type testStatus string

const (
	testPassed  testStatus = "passed"
	testFailed  testStatus = "failed"
	testUnknown testStatus = "unknown"
)

type testAttempt struct {
	revision string
	status   testStatus
}

type testRuns struct {
	initial   string
	task      scenario
	mu        sync.Mutex
	tested    map[[2]string]testAttempt
	submitted map[string]string
}

func newTestRuns(task scenario) *testRuns {
	return &testRuns{task: task, tested: map[[2]string]testAttempt{}, submitted: map[string]string{}}
}
func (r *testRuns) revision(root string) string {
	files, valid := submission(root, r.task)
	if !valid {
		return ""
	}
	return fingerprint(files)
}
func (r *testRuns) record(execution, invocation, revision string, status testStatus) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tested[[2]string{execution, invocation}] = testAttempt{revision, status}
}

func (r *testRuns) failedOriginal(execution, invocation string) bool {
	if r == nil || r.initial == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	a := r.tested[[2]string{execution, invocation}]
	return a.revision == r.initial && a.status == testFailed
}

// Classify missing proof without interpreting shell text or accepting
// a successful test of another revision. Only used after the turn settles.
func (r *testRuns) verificationGap(execution string, d turnEvidence) string {
	if r == nil || r.task.questions() || d.Verified {
		return ""
	}
	if len(d.Tests) > 0 {
		switch d.Tests[len(d.Tests)-1] {
		case testFailed:
			return "submitted_test_failed"
		case testUnknown:
			return "unknown_exit"
		default:
			return "later_edit"
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// An interrupted turn can record a test before it has a submission to compare.
	if r.submitted[execution] == "" {
		return "not_submitted"
	}
	gap := "no_standalone_test"
	for key, a := range r.tested {
		if key[0] != execution {
			continue
		}
		if a.revision == "" || a.status == testUnknown {
			return "unconfirmed_revision_or_exit"
		}
		gap = "different_revision"
	}
	return gap
}

// Only a designated test of the submitted bytes can change its verdict.
// Unrelated commands still contribute to failure and retry metrics.
func (r *testRuns) forSubmission(execution, invocation string) (testStatus, bool) {
	if r == nil || execution == "" || invocation == "" {
		return "", false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	attempt, ok := r.tested[[2]string{execution, invocation}]
	if !ok || attempt.revision == "" || attempt.revision != r.submitted[execution] {
		return "", false
	}
	return attempt.status, true
}

// A green command before an edit, or in a different execution, says
// nothing about the submitted revision. Hidden cases still judge the bytes.
type commandEvidence struct {
	tests    *testRuns
	failed   map[[2]string]bool
	verified map[string]bool
}

func (e commandEvidence) observe(c *caseReport, d *turnEvidence, event core.Event) {
	t := event.Tool
	if t.Recovered {
		return
	}
	c.ToolCalls++
	key := [2]string{event.ExecutionID, t.Name}
	retry := e.failed[key]
	if retry {
		c.ToolRetries++
	}
	failed := event.ToolFailed()
	switch t.Name {
	case "write_file", "edit_file":
		if !failed && !t.Skipped {
			delete(e.verified, event.ExecutionID)
		}
	case "command":
		c.Commands++
		failed = failed || event.CommandExitCode == nil || event.CommandStatus.Active()
		if !failed {
			c.CommandsOK++
		}
		if d != nil && len(d.Tests) == 0 && e.tests.failedOriginal(event.ExecutionID, t.InvocationID) {
			d.InitialFailure = true
		}
		if status, matched := e.tests.forSubmission(event.ExecutionID, t.InvocationID); matched {
			if failed && status == testPassed {
				status = testFailed
				if event.CommandExitCode == nil || event.CommandStatus.Active() {
					status = testUnknown
				}
			}
			if d != nil {
				d.Tests = append(d.Tests, status)
			}
			if status == testPassed {
				e.verified[event.ExecutionID] = true
			} else {
				delete(e.verified, event.ExecutionID)
			}
		}
	}
	e.failed[key] = failed
	if failed {
		c.ToolFailures++
	}
	if d == nil {
		return
	}
	d.ToolCalls++
	if failed {
		d.ToolFailures++
	}
	if retry {
		d.ToolRetries++
		if !failed {
			d.SuccessfulRetries++
		}
	}
	if t.Name == "command" {
		d.Commands++
		d.LastExit = event.CommandExitCode
		if failed {
			d.FailedCommands++
		}
	}
}

// Read the committed events rather than changing scheduling with an interceptor.
// Re-attempts count the next invocation of a failed tool in the same execution.
func collectEvents(ctx context.Context, client *core.Core, session string, c *caseReport, turns map[string]int, tests *testRuns) error {
	var cursor int64
	evidence := commandEvidence{tests: tests, failed: map[[2]string]bool{}, verified: map[string]bool{}}
	for {
		events, err := client.RuntimeEventsAfter(ctx, session, cursor, 128)
		if err != nil {
			return err
		}
		if len(events) == 0 {
			c.VerifiedTurns = len(evidence.verified)
			for id, n := range turns {
				if n > 0 && n <= len(c.Diagnostics) {
					d := &c.Diagnostics[n-1]
					d.Verified = evidence.verified[id]
					d.VerificationGap = tests.verificationGap(id, *d)
				}
			}
			return nil
		}
		for _, row := range events {
			if row.Cursor <= cursor {
				return errors.New("invalid event ordering")
			}
			cursor = row.Cursor
			var event core.Event
			if err := json.Unmarshal(row.Payload, &event); err != nil {
				return fmt.Errorf("decode runtime event: %w", err)
			}
			var turn *turnEvidence
			if n := turns[event.ExecutionID]; n > 0 && n <= len(c.Diagnostics) {
				turn = &c.Diagnostics[n-1]
			}
			switch event.Kind {
			case core.EventToolFinished:
				if turns != nil && turns[event.ExecutionID] == 0 {
					return errors.New("tool event outside benchmark turns")
				}
				evidence.observe(c, turn, event)
			case core.EventContextCompaction:
				if d := event.Compaction; d != nil && d.Stage == "failed" {
					if c.ErrorType == "turn_failed" {
						c.ErrorType = "compaction_failed"
					}
					c.CompactionFailure = d.FailureReason
				}
				if d := event.Compaction; d != nil && d.Stage == "completed" {
					c.Compactions++
					if turn != nil {
						turn.Compactions = append(turn.Compactions, compactionEvidence{Strategy: d.Strategy, Before: d.BeforeTokens, After: d.AfterTokens})
					}
					if d.Strategy == "prune" {
						c.Pruned++
					}
				}
			}
		}
	}
}
