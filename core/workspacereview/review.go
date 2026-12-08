// Package workspacereview exposes the bounded, read-only Git review collector
// used by Core RPC hosts and Lune's terminal frontends.
package workspacereview

import (
	"context"

	internal "github.com/afterlune/lune/core/internal/workspacereview"
)

type MaterialsSnapshot = internal.MaterialsSnapshot

var (
	ErrGitTimeout         = internal.ErrGitTimeout
	ErrGitOutputLimit     = internal.ErrGitOutputLimit
	ErrUntrackedReadLimit = internal.ErrUntrackedReadLimit
)

func CollectMaterials(workspace, requestedPath string) (string, bool, error) {
	return internal.CollectMaterials(workspace, requestedPath)
}

func CollectMaterialsSnapshot(workspace, requestedPath string) (MaterialsSnapshot, error) {
	return internal.CollectMaterialsSnapshot(workspace, requestedPath)
}

func CollectMaterialsSnapshotContext(ctx context.Context, workspace, requestedPath string) (MaterialsSnapshot, error) {
	return internal.CollectMaterialsSnapshotContext(ctx, workspace, requestedPath)
}

func RunGit(ctx context.Context, directory string, args ...string) ([]byte, error) {
	return internal.RunGit(ctx, directory, args...)
}

func Prompt(materials, targetPath string) string {
	return internal.Prompt(materials, targetPath)
}
