package client

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
)

type Config struct {
	Document                                           Params
	SavedKeys, AvailableCredentials, InheritedProfiles []string
	HasMCP, CanSaveSecrets                             bool
	SecretStorage                                      string
	MCPServers                                         map[string]Params
}
type ConfigImport struct {
	ID                           string
	Document                     Params
	SuppliedKeys, UnresolvedKeys []string
	HasMCP                       bool
}
type Saved struct {
	Reloaded, HotReloaded, ReloadPending, RequiresReconnect, NeedsSetup bool
	ReconnectError                                                      string
	MCPWarnings                                                         []string
}
type ProviderModel struct {
	ID, DisplayName                                             string
	ContextWindow, MaxOutputTokens                              int64
	SupportsInputImages, SupportsInputAudio, SupportsInputVideo bool
}
type TestResult struct {
	OK         bool
	Error      string
	DurationMs int64
	Models     []ProviderModel
}

func Import(ctx context.Context, helper, path string) (ConfigImport, error) {
	var out ConfigImport
	f, err := os.Open(path)
	if err != nil {
		return out, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 1<<20+1))
	if err != nil || len(data) > 1<<20 || !json.Valid(data) {
		return out, errors.New("choose a valid JSON configuration up to 1 MiB")
	}
	// Only the service extracts credentials. The editor receives a sanitized
	// document and an opaque, expiring reference to the pending import.
	err = Local(ctx, helper, "config/import", Params{"text": string(data)}, &out)
	return out, err
}
