package modelruntime

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// ContextKey binds opaque history to the effective service and model.
func ContextKey(providerName, effectiveModel string, providerConfig ProviderConfig) string {
	identity, _ := json.Marshal(struct {
		Provider         string `json:"provider"`
		Protocol         string `json:"protocol"`
		BaseURL          string `json:"base_url"`
		Model            string `json:"model"`
		ServerCompaction bool   `json:"server_compaction"`
		ContextScope     string `json:"context_scope,omitempty"`
	}{
		Provider: providerName, Protocol: providerConfig.Protocol, BaseURL: providerConfig.BaseURL,
		Model: effectiveModel, ServerCompaction: providerConfig.ServerCompaction, ContextScope: providerConfig.ContextScope,
	})
	digest := sha256.Sum256(identity)
	return hex.EncodeToString(digest[:])
}
