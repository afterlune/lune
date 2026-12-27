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
	return e.SandboxedCommandExecutor.Execute(ctx, req)
}

func (e labExecutor) run(ctx context.Context, readOnly bool, command string) (tool.CommandResult, error) {
	return e.Execute(ctx, tool.CommandRequest{Workspace: e.workspace, Command: command, Sandbox: tool.SandboxPolicy{PermissionMode: "workspace", Workspace: e.workspace, ReadOnlyWorkspace: readOnly}})
}

const commandCheck = "successful command after the final edit in every turn"

// A green command before an edit, or in a different execution, says
// nothing about the submitted revision. Hidden cases still judge the bytes.
type commandEvidence struct {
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
		delete(e.verified, event.ExecutionID)
	case "command":
		c.Commands++
		failed = failed || event.CommandExitCode == nil || event.CommandStatus.Active()
		if failed {
			delete(e.verified, event.ExecutionID)
		} else {
			e.verified[event.ExecutionID] = true
			c.CommandsOK++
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
func collectEvents(ctx context.Context, client *core.Core, session string, c *caseReport, turns map[string]int) error {
	var cursor int64
	evidence := commandEvidence{failed: map[[2]string]bool{}, verified: map[string]bool{}}
	for {
		events, err := client.RuntimeEventsAfter(ctx, session, cursor, 128)
		if err != nil {
			return err
		}
		if len(events) == 0 {
			c.VerifiedTurns = len(evidence.verified)
			for id, n := range turns {
				if n > 0 && n <= len(c.Diagnostics) {
					c.Diagnostics[n-1].Verified = evidence.verified[id]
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
