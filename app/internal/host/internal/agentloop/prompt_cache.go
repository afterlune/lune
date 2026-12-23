package agentloop

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/afterlune/lune/app/internal/host/internal/model"
)

func requestPromptCacheHint(state State, request model.ModelRequest) *model.PromptCacheHint {
	if request.Input == nil {
		return nil
	}
	prefixItems := responseInputItemCount(request.Input)
	if prefixItems == 0 {
		return nil
	}
	if state.RunID == "" || state.AgentID == "" || state.Provider == "" || request.Model == "" {
		return nil
	}
	return &model.PromptCacheHint{
		Key:         sessionCacheID(state),
		PrefixItems: prefixItems,
		ThreadID:    threadCacheID(state),
		TurnState:   state.PromptCacheTurnState,
	}
}

func sessionCacheID(state State) string {
	return cacheKey("session", state.RunID)
}

func threadCacheID(state State) string {
	return cacheKey("thread", state.RunID, state.AgentID)
}

func responseInputItemCount(input *model.ResponseInput) int {
	if input == nil {
		return 0
	}
	if len(input.Items) > 0 {
		return len(input.Items)
	}
	if input.Text != nil {
		return 1
	}
	return 0
}

func cacheKey(parts ...string) string {
	digest := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return "lune-" + hex.EncodeToString(digest[:16])
}
