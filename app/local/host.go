// Package local embeds Lune's workspace runtime in a Go application.
package local

import (
	"context"
	"errors"
	"io"
	"path/filepath"

	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	"github.com/afterlune/lune/app/adapters/storage/sqlite/session"
	"github.com/afterlune/lune/app/extensions/workspace"
	"github.com/afterlune/lune/app/internal/app"
	"github.com/afterlune/lune/app/internal/filelock"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/modelruntime"
	"github.com/afterlune/lune/app/internal/settings"
)

// ErrConfigConflict identifies a save based on an obsolete settings revision.
var ErrConfigConflict = settings.ErrConfigConflict

// Host is the process-local workspace owner.
type Host = app.LocalHost

// Session is a connection to one embedded workspace.
type Session = app.LocalSession
type Isolation = app.Isolation
type FileReview = app.FileReview
type Workspace = settings.WorkspaceRecord
type WorkspaceSession = settings.WorkspaceSessionRecord
type Task = session.TaskSummary
type TaskStatus = core.TaskStatus
type UnavailableWorkspaces = app.UnavailableWorkspaces

// Open starts a host with the application's absolute sandbox and Engram helper paths.
func Open(sandbox, engram string) (*Host, error) { return app.OpenLocal(sandbox, engram) }

// EstimateMessage estimates just the draft, using the host's media accounting.
// Actual request usage includes instructions, tools and retained context.
func EstimateMessage(text string, images int) int64 {
	parts := []model.ContentPart{model.InputText{Text: text}}
	for range images {
		parts = append(parts, model.InputImage{})
	}
	return modelruntime.EstimateInputItemTokens(model.InputMessage{Role: "user", Content: model.NewMessageContentParts(parts...)})
}

// TaskReceipt reads an exact local submission without submitting or recovering it.
func TaskReceipt(ctx context.Context, dir, id, submission string) (string, string, error) {
	state, err := workspace.StateDir(dir)
	if err != nil {
		return "", "", err
	}
	return session.ReadTaskReceipt(ctx, filepath.Join(state, sqlite.DatabaseFile), dir, id, submission)
}

// TryScheduleOwner elects a single clock per local application profile.
// A nil closer without an error means another process owns the clock.
// Claims still require the durable store transaction.
func TryScheduleOwner(dir string) (io.Closer, error) {
	lock, err := filelock.AcquireFileLock(filepath.Join(dir, "scheduler.lock"))
	if errors.Is(err, filelock.ErrFileLockInUse) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return lock, nil
}
