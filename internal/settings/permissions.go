package settings

import (
	"encoding/json"
	core "github.com/afterlune/lune/core"
	"os"
	"path/filepath"
)

// PermissionPresets reads only the user config. A checkout cannot grant itself access.
func PermissionPresets(s core.SessionSettings) (core.PermissionMode, core.PermissionMode) {
	var cfg struct {
		Runtime struct{ Permissions struct{ Normal, Plan string } }
	}
	if dir, err := UserSettingsDirectory(); err == nil {
		if raw, err := os.ReadFile(filepath.Join(dir, "config.json")); err == nil {
			if json.Unmarshal(raw, &cfg) != nil {
				return core.PermissionReadOnly, core.PermissionReadOnly
			}
		}
	}
	pick := func(saved, configured string) core.PermissionMode {
		if saved == "" {
			saved = configured
		}
		switch mode := core.PermissionMode(saved); mode {
		case "":
			return core.PermissionWorkspace
		case core.PermissionReadOnly, core.PermissionWorkspace, core.PermissionFullAccess:
			return mode
		case "auto":
			// Removed mode: old presets ran with workspace sandbox boundaries.
			return core.PermissionWorkspace
		default:
			return core.PermissionReadOnly
		}
	}
	return pick(s.PermissionMode, cfg.Runtime.Permissions.Normal), pick(s.PlanPermissionMode, cfg.Runtime.Permissions.Plan)
}
