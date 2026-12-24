package storage

import (
	"bytes"
	"encoding/json"
	"strings"
)

// These snapshot keys are read or updated independently by both stores.
// Other fields remain opaque to persistence.
const (
	FieldTitle             = "title"
	FieldArchived          = "archived"
	FieldDelegation        = "delegation"
	FieldWorkspaceIdentity = "workspace_identity"
	FieldAnalysis          = "analysis"
	FieldHistory           = "history"
	FieldOrigins           = "history_origins"
	FieldModelContext      = "model_context"
	FieldModelContextKey   = "model_context_key"
	FieldAgentContext      = "agent_context"
	FieldSettings          = "settings"
	FieldUsageRequests     = "usage_requests"
	FieldAgentUsage        = "agent_usage"
	FieldTaskUsage         = "task_usage"
	FieldSessionUsage      = "session_usage"
	FieldApprovals         = "approvals"
	FieldPathGrants        = "path_grants"
)

// UsageFields returns the fields changed together when recording usage.
func UsageFields() []string {
	return []string{FieldUsageRequests, FieldAgentUsage, FieldTaskUsage, FieldSessionUsage}
}

// ApprovalGrantFields binds a session approval to its associated path grants.
func ApprovalGrantFields() []string { return []string{FieldApprovals, FieldPathGrants} }

// ResetTaskUsage clears only the per-task counters.
func ResetTaskUsage(json.RawMessage) (json.RawMessage, error) {
	return json.RawMessage(`{"` + FieldTaskUsage + `":{}}`), nil
}

// SnapshotMetadata is the subset needed for session visibility and indexing.
type SnapshotMetadata struct {
	Title             string          `json:"title"`
	Archived          bool            `json:"archived"`
	WorkspaceIdentity string          `json:"workspace_identity"`
	Delegation        json.RawMessage `json:"delegation"`
}

// AcceptsApproval is checked inside the write transaction. Only a queued
// resume can carry an approval forward. Reject ambiguous or malformed flags.
func (q QueuedTurn) AcceptsApproval() bool {
	switch q.Status {
	case QueuedTurnActive, QueuedTurnPaused:
		return true
	case QueuedTurnQueued:
	default:
		return false
	}
	if !json.Valid(q.Request) {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(q.Request))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return false
	}
	resume := false
	var value json.RawMessage
	for dec.More() {
		key, err := dec.Token()
		if err != nil || dec.Decode(&value) != nil {
			return false
		}
		name, ok := key.(string)
		if !ok {
			return false
		}
		if strings.EqualFold(name, "resume") {
			if resume || name != "resume" || string(value) != "true" {
				return false
			}
			resume = true
		}
	}
	return resume
}
