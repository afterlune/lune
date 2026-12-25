package tools

import (
	"context"
	"path/filepath"

	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/taskdiff"
)

const maxDiffSourceBytes = taskdiff.MaxSourceBytes

func fileChange(path, before, after string) *publictool.ExecutionDetails {
	return taskdiff.Preview(path, before, after)
}

func (m *fileMutation) report(ctx context.Context, path resolvedToolPath, before, after string, captured bool) {
	if !path.internal {
		return
	}
	rel, err := filepath.Rel(path.scope, path.absolute)
	if err != nil || !filepath.IsLocal(rel) {
		return
	}
	taskdiff.Report(ctx, publictool.InvocationID(ctx), taskdiff.Write{
		Path: filepath.ToSlash(rel), BeforeVersion: m.version, AfterVersion: m.published,
		BeforeHash: m.beforeHash, AfterHash: m.afterHash, Before: before, After: after, Captured: captured,
	})
}
