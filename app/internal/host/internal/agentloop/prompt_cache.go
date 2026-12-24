package agentloop

import (
	"crypto/sha256"
	"encoding/hex"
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
