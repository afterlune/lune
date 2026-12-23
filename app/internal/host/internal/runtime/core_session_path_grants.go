package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	runtimepermission "github.com/afterlune/lune/app/internal/host/internal/tool"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func (c *Core) addSessionPathGrant(ctx context.Context, sessionID string, grant publictool.PathGrant) error {
	if c == nil || ctx == nil || sessionID == "" {
		return errors.New("core, context, and session id are required")
	}
	grant, err := canonicalSessionPathGrant(grant)
	if err != nil {
		return err
	}

	return c.withSessionLock(sessionID, func() error {
		return c.sessions.ModifyPathGrants(ctx, sessionID, c.workspace, func(previous json.RawMessage) (json.RawMessage, error) {
			var saved Session
			if err := json.Unmarshal(previous, &saved); err != nil {
				return nil, err
			}
			store := runtimepermission.NewSessionPathGrantStore(saved.PathGrants)
			store.Add(grant)
			saved.PathGrants = store.Snapshot()
			return json.Marshal(saved)
		})
	})
}

func canonicalSessionPathGrant(grant publictool.PathGrant) (publictool.PathGrant, error) {
	if grant.Access != publictool.PathRead && grant.Access != publictool.PathReadWrite {
		return publictool.PathGrant{}, fmt.Errorf("invalid path access %q", grant.Access)
	}
	if !filepath.IsAbs(grant.Path) {
		return publictool.PathGrant{}, errors.New("granted path must be absolute")
	}
	canonical, err := filepath.EvalSymlinks(filepath.Clean(grant.Path))
	if err != nil {
		return publictool.PathGrant{}, fmt.Errorf("resolve granted directory: %w", err)
	}
	info, err := os.Stat(canonical)
	if err != nil {
		return publictool.PathGrant{}, fmt.Errorf("inspect granted directory: %w", err)
	}
	if !info.IsDir() {
		return publictool.PathGrant{}, errors.New("granted path is not a directory")
	}
	grant.Path = canonical

	return grant, nil
}
