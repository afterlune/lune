package tools

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
)

// Only executors using the local filesystem can opt into PATH inspection.
// The search path is never included in model input.
type localCommandEnvironment interface {
	LocalCommandEnvironment(toolchainRoots []string) (shell, path string)
}

// Environment contains observed file matches, not guarantees that a sandbox
// will allow execution. Unknown facts are empty.
type Environment struct {
	Workspace, Shell      string
	FreshShellInWorkspace bool
	Found, Missing        string
}

type commandSnapshot struct {
	mode string
	read func() Environment
}

// Environment shares a lazy lookup across model rounds of the same execution.
// Filesystem access occurs outside the toolset lock.
func (t *Toolset) Environment(executionID, mode string, command bool) Environment {
	t.mu.Lock()
	workspace := t.workspace
	if !command || t.commandTool == nil {
		t.mu.Unlock()
		return Environment{Workspace: workspace}
	}
	snapshot, ok := t.environments[executionID]
	if !ok || snapshot.mode != mode {
		executor, _ := t.commandTool.Executor.(localCommandEnvironment)
		roots := slices.Clone(t.toolchainPaths)
		snapshot = commandSnapshot{mode: mode, read: sync.OnceValue(func() Environment {
			env := Environment{Workspace: workspace}
			if executor != nil {
				shell, path := executor.LocalCommandEnvironment(roots)
				env.Shell = shell
				if startup, ok := executor.(interface{ StartsFreshShellInWorkspace() bool }); ok {
					env.FreshShellInWorkspace = startup.StartsFreshShellInWorkspace()
				}
				env.Found, env.Missing = commandMatches(path)
			}
			return env
		})}
		if executionID != "" {
			if t.environments == nil {
				t.environments = make(map[string]commandSnapshot)
			}
			t.environments[executionID] = snapshot
		}
	}
	t.mu.Unlock()
	return snapshot.read()
}

// ForgetEnvironment discards the snapshot when an execution pauses or ends.
func (t *Toolset) ForgetEnvironment(executionID string) {
	t.mu.Lock()
	delete(t.environments, executionID)
	t.mu.Unlock()
}

func commandMatches(path string) (string, string) {
	dirs := filepath.SplitList(path)
	if len(dirs) == 0 {
		return "", ""
	}
	var found, missing []string
	for _, name := range []string{"find", "git", "grep", "rg"} {
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		matched, unknown := false, false
		for _, dir := range dirs {
			// Relative entries depend on the shell's working directory.
			if !filepath.IsAbs(dir) || (runtime.GOOS == "windows" && strings.HasPrefix(dir, "\\\\")) {
				unknown = true
				continue
			}
			info, err := os.Stat(filepath.Join(dir, name))
			if err != nil {
				if !os.IsNotExist(err) {
					unknown = true
				}
				continue
			}
			if info.Mode().IsRegular() && (runtime.GOOS == "windows" || info.Mode().Perm()&0111 != 0) {
				matched = true
				break
			}
		}
		if matched {
			found = append(found, name)
		} else if !unknown {
			missing = append(missing, name)
		}
	}
	return strings.Join(found, ", "), strings.Join(missing, ", ")
}
