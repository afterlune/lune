package core

import (
	"context"
	"errors"
	"reflect"

	projectconfig "github.com/afterlune/lune/app/internal/host/internal/config"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

// ConfigReloadResult reports whether ReloadProjectConfig applied immediately.
type ConfigReloadResult struct {
	Reloaded bool `json:"reloaded"`
}

// ReloadProjectConfig validates and atomically swaps model, runtime,
// attachment, extension config, and instruction settings without closing
// sessions or RPC connections. Running and paused turns retain their
// checkpointed snapshot.
func (c *Core) ReloadProjectConfig(ctx context.Context, projectConfig projectconfig.ProjectConfig, personalInstructions string) (ConfigReloadResult, error) {
	return c.ReloadWithExtensions(ctx, projectConfig, personalInstructions, nil)
}

// ReloadWithExtensions validates the entire candidate before changing live
// services. An install callback runs only when no turn can use the registry.
// On error the installer must leave its previous registrations intact.
func (c *Core) ReloadWithExtensions(ctx context.Context, projectConfig projectconfig.ProjectConfig, personalInstructions string, install func(AttachmentLimits) error) (ConfigReloadResult, error) {
	if c == nil || ctx == nil {
		return ConfigReloadResult{}, errors.New("core and context are required")
	}
	if err := ctx.Err(); err != nil {
		return ConfigReloadResult{}, err
	}
	c.mu.RLock()
	closed := c.closed || c.closing
	c.mu.RUnlock()
	if closed {
		return ConfigReloadResult{}, errors.New("core is closed")
	}

	c.settings.reload.Lock()
	defer c.settings.reload.Unlock()

	c.mu.RLock()
	closed = c.closed || c.closing
	c.mu.RUnlock()
	if closed {
		return ConfigReloadResult{}, errors.New("core is closed")
	}

	prev := c.currentConfig()
	if prev == nil {
		return ConfigReloadResult{}, errors.New("core configuration snapshot is unavailable")
	}

	next, configChanged, err := prev.resolve(projectConfig, personalInstructions)
	if err != nil {
		return ConfigReloadResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return ConfigReloadResult{}, err
	}
	if install != nil {
		if !c.settings.lifecycle.TryLock() {
			return ConfigReloadResult{}, ErrSessionBusy
		}
		defer c.settings.lifecycle.Unlock()
		c.mu.RLock()
		busy, closed := c.tasks.anyRunning(), c.closed || c.closing
		c.mu.RUnlock()
		if closed {
			return ConfigReloadResult{}, errors.New("core is closed")
		}
		if busy {
			return ConfigReloadResult{}, ErrSessionBusy
		}
		if err := install(resolvedLimits(next.attachmentLimits)); err != nil {
			return ConfigReloadResult{}, err
		}
	}
	if configChanged {
		c.callbackLimiter.SetLimit(next.models.ParallelLimit())
		c.settings.snapshot.Store(next)
		c.publishLiveAll(Event{Kind: EventConfigReloaded})
	}
	return ConfigReloadResult{Reloaded: true}, nil
}

func (c *Core) setAttachmentLimitsForTest(limits projectconfig.AttachmentLimits) {
	c.settings.reload.Lock()
	defer c.settings.reload.Unlock()
	prev := c.currentConfig()
	if prev == nil {
		c.settings.snapshot.Store(&runtimeSnapshot{attachmentLimits: limits})
		return
	}
	cloned := *prev
	cloned.attachmentLimits = limits
	c.settings.snapshot.Store(&cloned)
}

func (prev *runtimeSnapshot) resolve(projectConfig projectconfig.ProjectConfig, personalInstructions string) (*runtimeSnapshot, bool, error) {
	resolvedProject, err := projectconfig.LoadRegistered(prev.modelConfig, prev.modelProviders, &projectConfig, prev.maxParallelAgents, prev.extensionValidators)
	if err != nil {
		return nil, false, err
	}
	nextModelConfig := resolvedProject.ModelConfig()
	models, err := modelruntime.NewProviderCatalogWithHostProviders(nextModelConfig, prev.modelProviders, prev.protocolAdapters)
	if err != nil {
		return nil, false, err
	}

	executionDefaults := prev.hostExecution
	nextTaskDefaults := taskSettings{
		ContextWindow:        resolvedProject.Runtime.ContextWindow,
		ReserveOutputTokens:  resolvedProject.Runtime.ReserveOutputTokens,
		AutoCompact:          resolvedProject.Runtime.AutoCompact,
		AutoCompactThreshold: resolvedProject.Runtime.AutoCompactThreshold,
	}
	nextExtensions := projectconfig.CloneExtensions(resolvedProject.Extensions)
	configChanged := !reflect.DeepEqual(prev.resolvedModelConfig, nextModelConfig) ||
		prev.taskDefaults != nextTaskDefaults ||
		prev.executionDefaults != executionDefaults ||
		prev.runtimeConfig != resolvedProject.Runtime ||
		prev.personalInstructions != personalInstructions ||
		prev.attachmentLimits != resolvedProject.Attachments ||
		!reflect.DeepEqual(prev.extensionConfigs, nextExtensions)

	next := &runtimeSnapshot{
		models:               models,
		attachmentLimits:     resolvedProject.Attachments,
		runtimeConfig:        resolvedProject.Runtime,
		extensionConfigs:     nextExtensions,
		extensionValidators:  prev.extensionValidators,
		taskDefaults:         nextTaskDefaults,
		executionDefaults:    executionDefaults,
		personalInstructions: personalInstructions,
		modelConfig:          prev.modelConfig,
		resolvedModelConfig:  nextModelConfig,
		modelProviders:       prev.modelProviders,
		protocolAdapters:     prev.protocolAdapters,
		maxParallelAgents:    prev.maxParallelAgents,
		hostExecution:        prev.hostExecution,
	}

	return next, configChanged, nil
}
