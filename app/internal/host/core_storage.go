package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/afterlune/lune/app/internal/host/storage"
)

func sessionSnapshot(saved Session) (storage.Snapshot, error) {
	data, err := json.Marshal(saved)
	if err != nil {
		return storage.Snapshot{}, err
	}
	return storage.Snapshot{ID: saved.ID, Workspace: saved.Workspace, UpdatedAt: saved.UpdatedAt, Data: data}, nil
}

func (c *Core) decodeSession(ctx context.Context, snapshot storage.Snapshot) (Session, error) {
	var saved Session
	if err := json.Unmarshal(snapshot.Data, &saved); err != nil {
		return Session{}, fmt.Errorf("decode session %q: %w", snapshot.ID, err)
	}
	if saved.DataVersion != CurrentSessionDataVersion {
		return Session{}, fmt.Errorf("session %q has unsupported data version %d (expected %d)", snapshot.ID, saved.DataVersion, CurrentSessionDataVersion)
	}
	saved.prefix = snapshot.Prefix
	saved.ID, saved.Workspace, saved.UpdatedAt = snapshot.ID, snapshot.Workspace, snapshot.UpdatedAt
	if len(saved.History) == 0 {
		saved.History = json.RawMessage(`null`)
	}
	if saved.Settings.ModelProfile == "" {
		if snap := c.currentConfig(); snap != nil && snap.models != nil {
			saved.Settings.ModelProfile = snap.models.DefaultModel()
		}
	}
	saved.RequiresRebind = c.sessionRequiresRebind(saved.WorkspaceIdentity)
	return saved, nil
}

func newID() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", fmt.Errorf("create id: %w", err)
	}
	return hex.EncodeToString(value[:]), nil
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
