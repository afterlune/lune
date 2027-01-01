// Package local embeds Lune's workspace runtime in a Go application.
package local

import (
	"github.com/afterlune/lune/app/adapters/storage/sqlite/session"
	"github.com/afterlune/lune/app/internal/app"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

// Host is the process-local workspace owner.
type Host = app.LocalHost

// Session is a connection to one embedded workspace.
type Session = app.LocalSession
type Isolation = app.Isolation
type FileReview = app.FileReview
type Task = session.TaskSummary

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
