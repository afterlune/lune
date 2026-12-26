package core

import (
	"encoding/json"
	"log/slog"
	"sync"

	"github.com/afterlune/lune"
	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

type turnContext struct {
	resume *checkpointSummary
	logger *slog.Logger
	agent  *agentloop.Agent

	checkpointReader
	limiter           *lune.Limiter
	lastState         *agentloop.State
	committedRevision uint64
	requester         *usageTrackingRequester
	historyMu         sync.RWMutex
	history           *model.ResponseInput // provider-specific model context
	transcript        *model.ResponseInput
	contextKey        string
	sessionID         string
	taskOptions       agentloop.TaskOptions
	modelName         string
}

func (r *turnContext) SetSessionState(id string, transcript, modelContext *model.ResponseInput, contextKey string) {
	r.historyMu.Lock()
	defer r.historyMu.Unlock()
	r.sessionID = id
	r.lastState = nil
	r.committedRevision = 0
	if transcript == nil {
		r.transcript = nil
	} else {
		r.transcript = model.NewResponseInputItems(responseHistoryItems(transcript)...)
	}
	if modelContext == nil {
		modelContext = transcript
	}
	if modelContext == nil {
		r.history = nil
	} else {
		r.history = model.NewResponseInputItems(responseHistoryItems(modelContext)...)
	}
	r.contextKey = contextKey
}

func (r *turnContext) SessionHistory() *model.ResponseInput {
	r.historyMu.RLock()
	defer r.historyMu.RUnlock()
	if r.transcript == nil {
		return nil
	}
	return model.NewResponseInputItems(responseHistoryItems(r.transcript)...)
}

func (r *turnContext) ModelContextHistory() *model.ResponseInput {
	r.historyMu.RLock()
	defer r.historyMu.RUnlock()
	if r.history == nil {
		return nil
	}
	return model.NewResponseInputItems(responseHistoryItems(r.history)...)
}

func (r *turnContext) ContextKey() string {
	r.historyMu.RLock()
	defer r.historyMu.RUnlock()
	return r.contextKey
}

// storedApproval describes a durable tool approval wait captured in a checkpoint.
type storedApproval struct {
	Revision                    uint64
	extensions                  map[string]json.RawMessage
	PermissionMode              string
	ID                          string
	AgentID                     string
	RunID                       string
	InvocationID                string
	CallID                      string
	ExecutionID                 string
	Tool                        string
	Arguments                   json.RawMessage
	PathGrant                   *publictool.PathGrant
	Reason                      string
	Fingerprint                 string
	RequireExplicitConfirmation bool
}

// storedExternalWait describes a durable external tool suspension wait
// captured in a checkpoint.
type storedExternalWait struct {
	extensions   map[string]json.RawMessage
	Revision     uint64
	ID           string
	RunID        string
	InvocationID string
	CallID       string
	ExecutionID  string
	Wait         agentloop.PendingExternalWait
}

func (r *turnContext) LastState() (agentloop.State, bool) {
	if r == nil || r.lastState == nil {
		return agentloop.State{}, false
	}
	return *r.lastState, true
}

// ConversationState returns host metadata, separate from user-authored history.
func (r *turnContext) ConversationState() json.RawMessage {
	state := r.taskOptions.Conversation
	if r.lastState != nil {
		state = r.lastState.ConversationState()
	}
	data, _ := json.Marshal(state)
	return data
}
