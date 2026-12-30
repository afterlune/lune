package agentloop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"

	"github.com/afterlune/lune/app/internal/host/model"
)

func requestPromptCacheHint(state State, request model.ModelRequest, caps model.PromptCacheCapabilities) *model.PromptCacheHint {
	count := request.Input.ItemCount()
	if count == 0 || (!caps.Key && !caps.SessionAffinity && !caps.SharedPrefix) {
		return nil
	}
	hint := &model.PromptCacheHint{}
	if caps.Key || caps.SessionAffinity {
		if state.RunID == "" || state.AgentID == "" || state.Provider == "" || request.Model == "" {
			return nil
		}
		hint.Key = sessionCacheID(state)
	}
	if caps.SessionAffinity {
		hint.ThreadID = threadCacheID(state)
		hint.TurnState = state.PromptCacheTurnState
	}
	if caps.SharedPrefix {
		hint.PrefixItems = count
	}
	return hint
}

// SessionAffinity identifies a transport before a turn has input.
func SessionAffinity(runID, agentID string) model.PromptCacheHint {
	state := State{RunID: runID, AgentID: agentID}
	return model.PromptCacheHint{Key: sessionCacheID(state), ThreadID: threadCacheID(state)}
}

func sessionCacheID(state State) string {
	return cacheKey("session", state.RunID)
}

func threadCacheID(state State) string {
	return cacheKey("thread", state.RunID, state.AgentID)
}

func cacheKey(parts ...string) string {
	digest := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return "lune-" + hex.EncodeToString(digest[:16])
}

func (a *Agent) cacheCapabilities(modelID string) model.PromptCacheCapabilities {
	if provider, ok := a.requester.(PromptCacheRequester); ok {
		return provider.PromptCacheCapabilities(modelID)
	}
	return model.PromptCacheCapabilities{}
}

// manualCompactionRequest reconstructs a candidate from the current catalog.
// Only reuse it if it matches the last request and the committed history.
// No system text, schemas or provider routing tokens need a second durable copy.
func (a *Agent) manualCompactionRequest(ctx context.Context, runID string, opts TaskOptions, base model.ModelRequest) (model.ModelRequest, State) {
	state := State{
		RunID: runID, ExecutionID: opts.ExecutionID, AgentID: a.options.ID,
		Provider: a.options.Provider, Protocol: a.options.Protocol, Model: base.Model, Media: a.options.Media,
		PermissionOverride: opts.PermissionOverride, SelectedCategories: slices.Clone(opts.Conversation.Categories),
		SelectedTools: cloneSelectedTools(opts.Conversation.SelectedTools), Extensions: cloneExtensionState(opts.Extensions),
		PersonalInstructions: opts.PersonalInstructions, Goal: opts.Goal,
	}
	state.ContextWindow = opts.ContextWindow
	state.ReserveOutputTokens = opts.ReserveOutputTokens
	state.HostContext = opts.Conversation.HostContext
	if base.Input != nil {
		state.History = *model.NewResponseInputItems(base.Input.Items...)
	}
	caps := a.cacheCapabilities(base.Model)
	state.AppendOnlyTools = caps.AppendOnlyTools

	last := opts.Conversation.LastRequest
	if last.ID == "" || last.Binding == "" || last.Binding != opts.ModelContextKey ||
		last.Provider != a.options.Provider || last.Protocol != a.options.Protocol || last.Model != base.Model ||
		base.Input == nil || last.Items <= 0 || last.Items > len(base.Input.Items) {
		return base, state
	}
	if requestFingerprint(model.NewResponseInputItems(base.Input.Items[:last.Items]...)) != last.History {
		return base, state
	}
	mode := a.permissionMode(state)
	if mode != last.Mode {
		return base, state
	}
	tools, names, err := a.requestTools(ctx, state, mode, caps.AppendOnlyTools)
	if err != nil || requestFingerprint(tools) != last.Tools {
		return base, state
	}
	_, instructions, err := a.prepareHostContext(ctx, state, mode, names)
	if err != nil || requestFingerprint(instructions) != last.Instructions {
		return base, state
	}
	candidate := base
	if opts.ReasoningEffort != "" {
		candidate.Reasoning = &model.ReasoningConfig{Effort: opts.ReasoningEffort}
	}
	if requestFingerprint(candidate.Reasoning) != last.Reasoning {
		return base, state
	}
	candidate.Tools, candidate.Instructions = tools, instructions
	candidate.PromptCache = requestPromptCacheHint(state, candidate, caps)
	return candidate, state
}
