package client

import (
	"encoding/json"
	"time"
)

type Pending struct {
	Kind          string
	Approval      *Approval
	ToolRecovery  *ToolRecovery
	ExternalWait  *Wait
	UserQuestion  *QuestionRequest
	Interaction   *Interaction
	ModelRecovery *Recovery
}

type Approval struct {
	ID, AgentID, Tool, Reason   string
	Arguments                   json.RawMessage
	PathGrant                   *struct{ Path, Access string }
	RequireExplicitConfirmation bool
}
type ToolRecovery struct {
	InvocationID, Tool, AgentID string
	Arguments                   json.RawMessage
	RetryAllowed                bool
}
type Wait struct {
	WaitID, ToolInvocationID                     string
	ID, Tool, Kind, AgentID, Reason, ExecutionID string
	Metadata                                     json.RawMessage
}
type Interaction struct {
	ID, ServerName, AgentID string
	Request                 json.RawMessage
}

type QuestionRequest struct {
	ID, ExecutionID, RunID, InvocationID, CallID string
	Questions                                    []Question
	Draft                                        *QuestionDraft
}

func (q *QuestionRequest) Wait() Params {
	return Params{"executionId": q.ExecutionID, "runId": q.RunID, "invocationId": q.InvocationID, "callId": q.CallID}
}

type Question struct {
	ID, Question string
	Options      []struct {
		Label, Description string
		Recommended        bool
	}
}

type QuestionDraft struct {
	CurrentQuestionID string        `json:"current_question_id,omitempty"`
	Responses         []DraftAnswer `json:"responses"`
}

type DraftAnswer struct {
	QuestionID     string `json:"question_id"`
	SelectedOption int    `json:"selected_option"`
	Notes          string `json:"notes,omitempty"`
	CustomAnswer   string `json:"custom_answer,omitempty"`
	Confirmed      bool   `json:"confirmed"`
}

type Recovery struct {
	ExecutionID, CallID string
	Failure             Failure
}
type Failure struct {
	Source, Mode, Category, Code string
	Attempts, Uncertain          int
	Automatic, Unsent            bool
	ServerUntil                  time.Time `json:"server_until"`
	RetryNotBefore               time.Time `json:"retry_not_before"`
	StreamStarted                bool      `json:"stream_started"`
	StatusCode                   int       `json:"status_code"`
}

type Goal struct {
	ID, Objective, Status string
	Revision              int64
	TokensUsed            int64  `json:"tokens_used"`
	CachedTokens          int64  `json:"cached_tokens"`
	Budget                *int64 `json:"token_budget"`
	StopReason            string `json:"stop_reason"`
	NoInteractive         bool   `json:"no_interactive_decisions"`
}
type QueuedInput struct {
	Input, Version  string
	AttachmentNames []string
}

func (v *View) Recovery() *Recovery {
	for _, p := range v.Pending {
		if p.ModelRecovery != nil {
			return p.ModelRecovery
		}
	}
	return nil
}
func (v *View) Waiting() []string {
	var ids []string
	for _, turn := range v.State.Queue {
		if turn.Status == "queued" && !turn.Resuming {
			ids = append(ids, turn.ExecutionID)
		}
	}
	return ids
}
func (v *View) CanImplement() bool {
	return v.CompletedSourceID != "" && v.State.Task.Status == "idle" && len(v.State.Queue) == 0 && len(v.Pending) == 0
}
