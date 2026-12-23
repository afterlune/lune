package workspacereview

import (
	"context"

	corereview "github.com/afterlune/lune/app/extensions/coding/workspacereview"
)

const (
	maxUntrackedFileBytes int64 = 1 << 20
	maxMaterialsBytes           = 8 << 20
)

type MaterialsSnapshot = corereview.MaterialsSnapshot

var (
	ErrGitTimeout         = corereview.ErrGitTimeout
	ErrGitOutputLimit     = corereview.ErrGitOutputLimit
	ErrUntrackedReadLimit = corereview.ErrUntrackedReadLimit
)

func CollectMaterials(workspace, requestedPath string) (string, bool, error) {
	return corereview.CollectMaterials(workspace, requestedPath)
}

func CollectMaterialsSnapshot(workspace, requestedPath string) (MaterialsSnapshot, error) {
	return corereview.CollectMaterialsSnapshot(workspace, requestedPath)
}

func CollectMaterialsSnapshotContext(ctx context.Context, workspace, requestedPath string) (MaterialsSnapshot, error) {
	return corereview.CollectMaterialsSnapshotContext(ctx, workspace, requestedPath)
}

func RunGit(ctx context.Context, directory string, args ...string) ([]byte, error) {
	return corereview.RunGit(ctx, directory, args...)
}

func runGit(ctx context.Context, directory string, args ...string) ([]byte, error) {
	return corereview.RunGit(ctx, directory, args...)
}

func Prompt(materials, targetPath string) string {
	return corereview.Prompt(materials, targetPath)
}
