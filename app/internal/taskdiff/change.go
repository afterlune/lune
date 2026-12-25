// Package taskdiff folds confirmed workspace writes into task-local changes.
package taskdiff

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/afterlune/lune/app/internal/host/tool"
)

const MaxBaselineBytes = 32 << 20

// Write is private to the invocation. Never serialize it into a tool result.
type Write struct {
	Path, BeforeVersion, AfterVersion, BeforeHash, AfterHash string
	Before, After                                            string `json:"-"`
	Captured                                                 bool
}
type captureKey struct{}
type capture struct {
	id    string
	write *Write
}

// Capture attaches a destination to one invocation, outside the model and event stream.
func Capture(ctx context.Context, id string) (context.Context, *Write) {
	w := new(Write)
	return context.WithValue(ctx, captureKey{}, capture{id, w}), w
}
func Report(ctx context.Context, id string, w Write) {
	if c, ok := ctx.Value(captureKey{}).(capture); ok && id != "" && c.id == id {
		*c.write = w
	}
}

// File describes only the change made by this execution. A mixed chain has
// no attributable net patch, even if the bytes eventually match the baseline.
type File struct {
	Path       string          `json:"path"`
	Kind       string          `json:"kind"`
	BeforeHash string          `json:"beforeHash,omitempty"`
	AfterHash  string          `json:"afterHash,omitempty"`
	Added      int             `json:"added"`
	Removed    int             `json:"removed"`
	Lines      []tool.DiffLine `json:"lines,omitempty"`
	Truncated  bool            `json:"truncated,omitempty"`
	Omitted    string          `json:"omitted,omitempty"`
}

type Entry struct {
	File        File
	LastVersion string
	Baseline    string `json:"-"`
}

func (e Entry) Visible() bool { return e.File.Kind == "mixed" || e.File.BeforeHash != e.File.AfterHash }

// Fold keeps the first preimage and the latest confirmed postimage only.
// A zero net change still needs a version until the task ends.
func Fold(e Entry, w Write, remaining int) Entry {
	f := e.File
	if f.Path == "" {
		f.Path, f.BeforeHash, f.Kind = w.Path, w.BeforeHash, "modified"
		if w.BeforeHash == "" {
			f.Kind = "created"
		}
		if len(w.Before) > remaining {
			f.Omitted = "budget"
		} else if w.Captured {
			e.Baseline = w.Before
		}
	} else if e.LastVersion != w.BeforeVersion {
		f.Kind = "mixed"
	}
	if w.AfterVersion == "" {
		f.Kind = "mixed"
	}
	f.AfterHash = w.AfterHash
	f.Lines, f.Added, f.Removed, f.Truncated = nil, 0, 0, false
	switch {
	case f.Kind == "mixed":
		f.Omitted = "mixed"
		f.BeforeHash, f.AfterHash = "", ""
	case f.Omitted != "":
	case !w.Captured || len(w.Before) > MaxSourceBytes || len(w.After) > MaxSourceBytes:
		f.Omitted = "size"
	case !utf8.ValidString(e.Baseline) || !utf8.ValidString(w.After) || strings.ContainsRune(e.Baseline, 0) || strings.ContainsRune(w.After, 0):
		f.Omitted = "binary"
	case f.BeforeHash != f.AfterHash:
		details := Preview(f.Path, e.Baseline, w.After)
		if details == nil {
			f.Omitted = "size"
			break
		}
		preview := details.Changes[0]
		f.Lines, f.Added, f.Removed, f.Truncated = preview.Lines, preview.Added, preview.Removed, preview.Truncated
	}
	if f.Omitted != "" {
		e.Baseline = ""
	}
	e.File, e.LastVersion = f, w.AfterVersion
	return e
}

// Page is ordered by workspace-relative path. Continue with ExecutionID and Next.
type Page struct {
	ExecutionID string `json:"executionId"`
	Status      string `json:"status"`
	Unverified  bool   `json:"unverified"`
	Files       []File `json:"files"`
	Next        string `json:"next,omitempty"`
}

const MaxPage = 8
