package tools

import "github.com/afterlune/lune/app/internal/host/ext"

// Capabilities reports that direct execution enforces no isolation.
func (DirectCommandExecutor) Capabilities() []ext.Capability { return nil }
