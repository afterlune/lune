package settings

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/afterlune/lune/app/internal/host/model"
)

// Cache only supplier metadata, scoped to the endpoint and credential.
func terminalCatalogKey(name string, p model.ProviderConfig) string {
	return fmt.Sprintf("terminal.models.%x", sha256.Sum256([]byte(name+"\x00"+p.Protocol+"\x00"+p.BaseURL+"\x00"+p.APIKey)))
}

func (s *Store) CachedTerminalModels(name string, p model.ProviderConfig) []ProviderModelInfo {
	if s == nil {
		return nil
	}
	raw, ok, err := s.setting(terminalCatalogKey(name, p))
	if err != nil || !ok {
		return nil
	}
	var models []ProviderModelInfo
	if json.Unmarshal([]byte(raw), &models) != nil {
		return nil
	}
	return models
}

func (s *Store) RefreshTerminalModels(ctx context.Context, name string, p model.ProviderConfig) ([]ProviderModelInfo, error) {
	models, err := fetchOrderedModels(ctx, providerHTTPClient(), p.Protocol, p.BaseURL, p.APIKey)
	if err != nil {
		return nil, err
	}
	if len(models) == 0 {
		return nil, errors.New("no compatible models returned")
	}
	if s != nil {
		data, err := json.Marshal(models)
		if err != nil {
			return nil, err
		}
		if err = s.saveSetting(terminalCatalogKey(name, p), string(data)); err != nil {
			return models, err
		}
	}
	return models, nil
}
