package tool

import "github.com/afterlune/lune/core/internal/ext"

// Capabilities reports the policy contract this executor enforces. It does not
// claim that every sandbox mode denies network access or confines the filesystem.
func (SandboxedCommandExecutor) Capabilities() []ext.Capability {
	return []ext.Capability{"sandbox-policy"}
}

// Capabilities reports that direct execution enforces no isolation.
func (DirectCommandExecutor) Capabilities() []ext.Capability { return nil }
