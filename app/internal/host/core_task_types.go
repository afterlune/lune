package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	publicmodel "github.com/afterlune/lune/app/internal/host/model"
)

type TaskStatus string

const (
	TaskIdle      TaskStatus = "idle"
	TaskQueued    TaskStatus = "queued"
	TaskRunning   TaskStatus = "running"
	TaskPaused    TaskStatus = "paused"
	TaskCompleted TaskStatus = "completed"
	TaskFailed    TaskStatus = "failed"
	TaskCancelled TaskStatus = "cancelled"
	TaskDiscarded TaskStatus = "discarded"
)

// Processing reports whether the host is running or scheduling a turn.
// A paused turn retains its identity but is waiting for an explicit decision.
func (s TaskStatus) Processing() bool { return s == TaskRunning || s == TaskQueued }

// HasPendingWork also includes paused turns and separately queued input.
func (s TaskStatus) HasPendingWork(queueCount int) bool {
	return s.Processing() || s == TaskPaused || queueCount > 0
}

type TaskInput struct {
	Raw         json.RawMessage
	attachments *attachmentLayout
}

// The layout stays with the queued input. The model receives only the
// original content parts, and editor previews never include file bodies.
type attachmentLayout struct {
	Names []string `json:"names"`
	Parts int      `json:"parts"`
}

// NewAttachedTaskInput binds an editable prompt to a suffix of already
// validated attachment parts. Filenames alone cannot identify that suffix.
func NewAttachedTaskInput(prompt string, names []string, parts []publicmodel.ContentPart) (TaskInput, error) {
	if len(names) == 0 || len(parts) < len(names) {
		return TaskInput{}, errors.New("invalid attachment layout")
	}
	layout := &attachmentLayout{Names: append([]string(nil), names...), Parts: len(parts)}
	if prompt != "" {
		parts = append([]publicmodel.ContentPart{publicmodel.InputText{Text: prompt}}, parts...)
	}
	input, err := NewTaskInput(publicmodel.NewResponseInputItems(publicmodel.InputMessage{Role: publicmodel.RoleUser, Content: publicmodel.NewMessageContentParts(parts...)}))
	input.attachments = layout
	return input, err
}

func NewTaskInput[T any](value T) (TaskInput, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return TaskInput{}, fmt.Errorf("encode task input: %w", err)
	}
	return TaskInput{Raw: raw}, nil
}

func ParseTaskInput(line string) (TaskInput, error) {
	line = strings.TrimSpace(line)
	if line == "" {
		return TaskInput{}, errors.New("input is empty")
	}
	if json.Valid([]byte(line)) {
		var value any
		if err := json.Unmarshal([]byte(line), &value); err == nil {
			switch value.(type) {
			case string, []any:
				return TaskInput{Raw: json.RawMessage(line)}, nil
			}
		}
	}
	return NewTaskInput(line)
}

type TaskRequest struct {
	PermissionLimit PermissionMode
	SessionID       string
	Input           TaskInput
	// Model optionally overrides the selected profile's API model identifier for this task.
	Model                  string
	MaxToolRounds          int
	Execution              ExecutionOptions
	Extensions             map[string]json.RawMessage
	NoInteractiveDecisions bool
	ResponseText           *publicmodel.ResponseText
}

type TaskState struct {
	Retrying   bool `json:"retrying,omitempty"`
	delegation *delegation
	Status     TaskStatus `json:"status"`
	SessionID  string     `json:"sessionId"`
	TaskID     string     `json:"taskId,omitempty"`
	// ExecutionID identifies the logical run across pause and resume attempts.
	ExecutionID          string           `json:"executionId,omitempty"`
	QueueID              string           `json:"queueId,omitempty"`
	MaxOutputTokens      int64            `json:"maxOutputTokens,omitempty"`
	ContextWindow        int64            `json:"contextWindow,omitempty"`
	ReserveOutputTokens  int64            `json:"reserveOutputTokens,omitempty"`
	AutoCompact          bool             `json:"autoCompact,omitempty"`
	AutoCompactThreshold float64          `json:"autoCompactThreshold,omitempty"`
	Goal                 string           `json:"goal,omitempty"`
	MaxToolRounds        int              `json:"maxToolRounds,omitempty"`
	ModelOverride        string           `json:"modelOverride,omitempty"`
	ModelProfile         string           `json:"modelProfile,omitempty"`
	Provider             string           `json:"provider,omitempty"`
	Model                string           `json:"model,omitempty"`
	ReasoningEffort      string           `json:"reasoningEffort,omitempty"`
	Execution            ExecutionOptions `json:"execution,omitempty"`
}

// ExecutionOptions configures limits and timeouts for one Agent run. Config
// values become host defaults; task request values override only non-zero fields.
// Omitting recovery options keeps the checkpoint limits. Supplying options
// applies non-zero fields to the current host defaults. An empty set resets all limits to those defaults.
type ExecutionOptions struct {
	// Recovery and RecoverySource are pinned at admission by the workspace host.
	RecoverySource string `json:"recovery_source,omitempty"`
	Recovery       string `json:"recovery,omitempty"`
	// ModelMaxAttempts includes the first request; zero defaults to three, one disables retry.
	ModelMaxAttempts int `json:"model_max_attempts,omitempty"`
	// MaxSteps limits each run or resume. A resolved zero allows unlimited steps.
	MaxSteps       int           `json:"max_steps,omitempty"`
	MaxConcurrency int           `json:"max_concurrency,omitempty"`
	ModelTimeout   time.Duration `json:"model_timeout,omitempty"`
	ToolTimeout    time.Duration `json:"tool_timeout,omitempty"`
	// TokenBudget caps total input and output tokens across the whole execution.
	// Zero means unlimited when effective; task overrides inherit the host
	// default at zero. Recovery may raise or replace this absolute total cap.
	TokenBudget int64 `json:"token_budget,omitempty"`
}
