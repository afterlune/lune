package app

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"

	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	"github.com/afterlune/lune/app/adapters/storage/sqlite/session"
	"github.com/afterlune/lune/app/extensions/workspace"
	core "github.com/afterlune/lune/app/internal/host"
)

// UnavailableWorkspaces identifies missing portions of a task listing.
// It excludes database diagnostics and command or model payloads.
type UnavailableWorkspaces []string

func (paths UnavailableWorkspaces) Error() string {
	return "Tasks unavailable for " + strings.Join(paths, ", ")
}

// Tasks reads the shared queue and receipts without starting work or opening
// a new workspace. Only this host's live sessions supply interaction details.
// On an UnavailableWorkspaces error, the other workspaces' rows are usable.
func (h *LocalHost) Tasks(ctx context.Context) ([]session.TaskSummary, error) {
	if err := h.acquire(); err != nil {
		return nil, err
	}
	defer h.users.Done()
	w := h.spaces
	w.lifecycleMu.Lock()
	spaces, err := w.store.ListWorkspaces(true)
	if err != nil {
		w.lifecycleMu.Unlock()
		return nil, err
	}
	live := map[string]*webWorkspaceEntry{}
	for _, e := range w.entries {
		e.attached++
		live[e.workspace.Path] = e
	}
	w.lifecycleMu.Unlock()
	defer func() {
		w.lifecycleMu.Lock()
		defer w.lifecycleMu.Unlock()
		for _, e := range live {
			e.attached--
		}
	}()
	var tasks []session.TaskSummary
	var unavailable UnavailableWorkspaces
	for _, sp := range spaces {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var rows []session.TaskSummary
		state, err := workspace.StateDir(sp.Path)
		if err == nil {
			rows, err = session.ReadTasks(ctx, filepath.Join(state, sqlite.DatabaseFile), sp.Path)
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			unavailable = append(unavailable, sp.Path)
			continue
		}
		for i := range rows {
			t := &rows[i]
			switch t.Status {
			case "running", "paused", "queued":
			default:
				continue
			}
			if e := live[sp.Path]; e != nil {
				rt, err := e.core.OpenSessionRuntimeReadOnly(ctx, t.SessionID)
				if errors.Is(err, core.ErrSessionInUse) {
					t.Occupied = true
					continue
				}
				if err != nil {
					continue
				}
				view, err := rt.ControlView(ctx)
				if closeErr := rt.Close(context.Background()); closeErr != nil {
					return nil, closeErr
				}
				if err != nil || view.State.Task.ExecutionID != t.ExecutionID {
					continue
				}
				t.Status = string(view.State.Task.Status)
				if view.State.Task.Model != "" {
					t.Model = view.State.Task.Model
				}
				for _, p := range view.Pending {
					switch {
					case p.Approval != nil:
						t.Waiting = "Approval"
						t.Tool = p.Approval.Tool
					case p.ExternalWait != nil:
						t.Waiting = "Waiting"
						t.Tool = p.ExternalWait.Tool
						if t.Tool == "ask_user" {
							t.Waiting = "Question"
						}
					case p.ToolRecovery != nil:
						t.Waiting = "Verify tool result"
					case p.ModelRecovery != nil:
						t.Waiting = "Model recovery"
					}
					if t.Waiting != "" {
						break
					}
				}
			} else {
				lock, err := session.AcquireSessionLock(state, t.SessionID)
				if err != nil {
					t.Occupied = errors.Is(err, session.ErrSessionInUse)
				} else {
					lock.Close()
				}
			}
		}
		tasks = append(tasks, rows...)
	}
	slices.SortStableFunc(tasks, func(a, b session.TaskSummary) int {
		rank := func(t session.TaskSummary) int {
			if t.Waiting != "" {
				return 0
			}
			switch t.Status {
			case "running":
				return 1
			case "paused":
				return 2
			case "queued":
				return 3
			}
			return 4
		}
		if r := rank(a) - rank(b); r != 0 {
			return r
		}
		return b.Updated.Compare(a.Updated)
	})
	if len(unavailable) > 0 {
		return tasks, unavailable
	}
	return tasks, nil
}
