package access_test

import (
	"github.com/afterlune/lune"
	"github.com/afterlune/lune/app/access"
	"github.com/afterlune/lune/app/internal/host/tool"
	"testing"
)

func TestProfiles(t *testing.T) {
	for mode, allowed := range map[access.Mode]int{access.ReadOnly: 1, access.Workspace: 2, access.FullAccess: 4, "invalid": 0} {
		for i, a := range []lune.Access{lune.Read, lune.Write, lune.Network, lune.ExternalWrite, 255} {
			ctx, err := mode.Authorize(t.Context(), lune.Definition{Access: a}, lune.Call{})
			if (err == nil) != (i < allowed) || err == nil && tool.PermissionModeFromContext(ctx) != string(mode) {
				t.Fatalf("%q access %d: %v", mode, a, err)
			}
		}
	}
}
