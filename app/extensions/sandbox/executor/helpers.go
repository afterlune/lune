package executor

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/afterlune/lune/app/extensions/sandbox/sandbox"
	"github.com/afterlune/lune/app/internal/host/ext"
)

const maxCommandOutput = 1 << 20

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

type limitedBuffer struct {
	mu        sync.Mutex
	limit     int
	data      []byte
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if remaining := b.limit - len(b.data); remaining > 0 {
		if len(p) > remaining {
			b.data = append(b.data, p[:remaining]...)
			b.truncated = true
		} else {
			b.data = append(b.data, p...)
		}
	} else if len(p) > 0 {
		b.truncated = true
	}
	return len(p), nil
}

func (b *limitedBuffer) String() (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Clone(string(b.data)), b.truncated
}
