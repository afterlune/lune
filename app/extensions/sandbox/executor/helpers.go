package executor

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/afterlune/lune/app/extensions/sandbox/sandbox"
	"github.com/afterlune/lune/app/internal/host/ext"
)

// Capabilities reports the policy contract this executor enforces.
func (SandboxedCommandExecutor) Capabilities() []ext.Capability {
	if runtime.GOOS == "linux" && sandbox.Diagnostics().BwrapAvailable {
		return []ext.Capability{"sandbox-policy", "worker", "pty"}
	}
	if runtime.GOOS == "windows" {
		return []ext.Capability{"sandbox-policy", "advisory-read-only", "worker"}
	}
	return []ext.Capability{"sandbox-policy", "worker"}
}

func workspaceSandboxCacheDir(workspace string) (string, error) {
	root, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("locate user cache directory: %w", err)
	}
	canonical, err := canonicalPath(workspace)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256([]byte(canonical))
	path := filepath.Join(root, "lune", "sandbox", hex.EncodeToString(digest[:16]))
	if err := os.MkdirAll(path, 0700); err != nil {
		return "", fmt.Errorf("create workspace sandbox cache: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("resolve workspace sandbox cache: %w", err)
	}
	return resolved, nil
}
