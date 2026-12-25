package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/modelauth"
	"github.com/afterlune/lune/app/internal/settings"
)

// A terminal catalog is rebuilt from the original configuration on every
// reload. Discovered profiles never become manual profiles on the next pass.
type terminalCatalog struct {
	store     *settings.Store
	manager   *modelauth.Manager
	base      core.ProjectConfig
	providers map[string]model.ProviderConfig
	mu        sync.Mutex
	models    map[string][]settings.ProviderModelInfo
}

func newTerminalCatalog(store *settings.Store, manager *modelauth.Manager, base core.ProjectConfig) *terminalCatalog {
	cat := &terminalCatalog{base: base, store: store, manager: manager, providers: map[string]model.ProviderConfig{}, models: map[string][]settings.ProviderModelInfo{}}
	for name, p := range base.Models.Providers {
		switch p.Protocol {
		case "responses", "chat-completions", "anthropic-messages", "gemini-native":
		default:
			continue
		}
		if p.Protocol == "gemini-native" && p.BaseURL == "" {
			p.BaseURL = "https://generativelanguage.googleapis.com/v1beta"
		}
		if p.BaseURL == "" {
			continue
		}
		if p.APIKey == "" {
			switch strings.TrimRight(p.BaseURL, "/") {
			case "https://api.openai.com/v1", "https://api.anthropic.com", "https://api.deepseek.com", "https://generativelanguage.googleapis.com/v1beta":
				continue
			}
		}
		cat.providers[name] = p
		cat.models[name] = store.CachedTerminalModels(name, p)
	}
	return cat
}

func (cat *terminalCatalog) apply(c *model.Config) {
	for name, list := range cat.models {
		p, ok := c.Providers[name]
		source := cat.providers[name]
		if p.Protocol == "gemini-native" && p.BaseURL == "" {
			p.BaseURL = "https://generativelanguage.googleapis.com/v1beta"
		}
		if !ok || p.Protocol != source.Protocol || p.BaseURL != source.BaseURL || p.APIKey != source.APIKey {
			continue
		}
		existing := make(map[string][]string)
		for id, profile := range c.Profiles {
			if profile.Provider == name {
				existing[profile.Model] = append(existing[profile.Model], id)
			}
		}
		for i, m := range list {
			if m.ID == "" || m.ContextWindow < 0 || m.MaxOutputTokens < 0 {
				continue
			}
			ids := existing[m.ID]
			if len(ids) == 0 {
				id := fmt.Sprintf("discovered:%x", sha256.Sum256([]byte(name+"\x00"+m.ID)))
				if _, taken := c.Profiles[id]; taken {
					continue
				}
				limit := m.MaxOutputTokens
				if p.Protocol == "anthropic-messages" && limit == 0 {
					limit = 4096
				}
				c.Profiles[id] = model.ModelProfile{
					Provider: name, Model: m.ID,
					SupportsInputImages: m.SupportsInputImages,
					SupportsInputAudio:  p.Protocol != "anthropic-messages" && m.SupportsInputAudio,
					SupportsInputVideo:  p.Protocol == "gemini-native" && m.SupportsInputVideo,
					MaxOutputTokens:     limit,
				}
				ids = []string{id}
			}
			for _, id := range ids {
				profile := c.Profiles[id]
				profile.CatalogOrder = i + 1
				if profile.DisplayName == "" {
					profile.DisplayName = m.DisplayName
				}
				if profile.ContextWindow == 0 || m.ContextWindow > 0 && m.ContextWindow < profile.ContextWindow {
					profile.ContextWindow = m.ContextWindow
				}
				if profile.MaxOutputTokens == 0 {
					profile.MaxOutputTokens = m.MaxOutputTokens
				}
				c.Profiles[id] = profile
			}
		}
	}
}

func (cat *terminalCatalog) reload(ctx context.Context, client *core.Core) error {
	cat.mu.Lock()
	defer cat.mu.Unlock()
	project, _, err := withTerminalAccounts(ctx, cat.manager, nil, cat.base)
	if err != nil {
		return err
	}
	cat.apply(&project.Models)
	_, err = client.ReloadProjectConfig(ctx, project, hostPersonalInstructions(projectMCPServers(project), true))
	return err
}

func (cat *terminalCatalog) refresh(ctx context.Context, client *core.Core) error {
	return cat.refreshWith(ctx, func() error { return cat.reload(ctx, client) })
}
func (cat *terminalCatalog) refreshWith(ctx context.Context, reload func() error) error {
	accounts, readErr := cat.manager.Accounts(ctx)
	var jobs []func(context.Context) error
	for _, account := range accounts {
		if account.Connected {
			jobs = append(jobs, func(ctx context.Context) error { return cat.manager.RefreshModels(ctx, account) })
		}
	}
	names := make([]string, 0, len(cat.providers))
	for name := range cat.providers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		jobs = append(jobs, func(ctx context.Context) error {
			models, err := cat.store.RefreshTerminalModels(ctx, name, cat.providers[name])
			if len(models) > 0 {
				cat.mu.Lock()
				cat.models[name] = models
				cat.mu.Unlock()
			}
			return err
		})
	}
	if len(jobs) == 0 {
		return readErr
	}
	results := make(chan error, len(jobs))
	for _, job := range jobs {
		go func() {
			bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			results <- job(bounded)
		}()
	}
	for range jobs {
		readErr = errors.Join(readErr, <-results)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return errors.Join(readErr, reload())
}
