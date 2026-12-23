// Package askuser implements the ask_user tool and draft persistence on top
// of Core's generic SuspendError/CompleteExternalWait and DocumentStore APIs.
package askuser

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/storage"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

const (
	// ToolName is the declared model-visible tool name.
	ToolName = "ask_user"
	// WaitKind identifies ask_user suspensions in ExternalWaitInfo.Kind.
	WaitKind = "user_question"
	// DraftNamespace is the DocumentStore namespace for unsubmitted drafts.
	DraftNamespace = "lune.askuser.draft"
)

// QuestionOption describes one suggested option for a question.
type QuestionOption struct {
	Label       string `json:"label"`
	Description string `json:"description"`
	Recommended bool   `json:"recommended,omitempty"`
}

// QuestionItem describes one question in an ask_user batch.
type QuestionItem struct {
	ID       string           `json:"id"`
	Question string           `json:"question"`
	Options  []QuestionOption `json:"options"`
}

// QuestionResponse carries the user's answer to one question.
type QuestionResponse struct {
	QuestionID string `json:"question_id"`
	Answer     string `json:"answer"`
}

// DraftResponse stores one unsubmitted question draft response.
type DraftResponse struct {
	QuestionID     string `json:"question_id"`
	SelectedOption int    `json:"selected_option"`
	Notes          string `json:"notes"`
	CustomAnswer   string `json:"custom_answer"`
	Confirmed      bool   `json:"confirmed"`
}

// Draft stores unsubmitted answers without resuming the model.
type Draft struct {
	CurrentQuestionID string          `json:"current_question_id,omitempty"`
	Responses         []DraftResponse `json:"responses,omitempty"`
	RawPayload        json.RawMessage `json:"raw_payload,omitempty"`
}

// Request identifies a durable wait for a lead-agent clarification.
type Request struct {
	ID           string          `json:"id"`
	AgentID      string          `json:"agentId"`
	RunID        string          `json:"runId"`
	InvocationID string          `json:"invocationId"`
	CallID       string          `json:"callId"`
	ExecutionID  string          `json:"executionId"`
	Questions    []QuestionItem  `json:"questions,omitempty"`
	Draft        *Draft          `json:"draft,omitempty"`
	DraftPayload json.RawMessage `json:"draftPayload,omitempty"`
}

// Answer resumes one persisted clarification wait.
type Answer struct {
	ExecutionID  string             `json:"executionId"`
	RunID        string             `json:"runId"`
	InvocationID string             `json:"invocationId"`
	CallID       string             `json:"callId"`
	Answers      []QuestionResponse `json:"answers"`
}

// RequestFromExternalWait converts a generic core.ExternalWaitInfo with
// Kind == WaitKind into an askuser.Request.
func RequestFromExternalWait(info core.ExternalWaitInfo) (Request, bool) {
	if info.Kind != WaitKind {
		return Request{}, false
	}
	req := Request{
		ID:           info.ID,
		AgentID:      info.AgentID,
		RunID:        info.RunID,
		InvocationID: info.InvocationID,
		CallID:       info.CallID,
		ExecutionID:  info.ExecutionID,
	}
	if len(info.Metadata) > 0 {
		var questions []QuestionItem
		if err := json.Unmarshal(info.Metadata, &questions); err == nil {
			req.Questions = questions
		}
	}
	return req, true
}

// WaitKey identifies one pending ask_user suspension.
type WaitKey struct {
	ExecutionID  string `json:"execution_id"`
	RunID        string `json:"run_id"`
	InvocationID string `json:"invocation_id"`
	CallID       string `json:"call_id"`
}

// WaitKeyFromAnswer builds a WaitKey from an Answer.
func WaitKeyFromAnswer(a Answer) WaitKey {
	return WaitKey{
		ExecutionID:  a.ExecutionID,
		RunID:        a.RunID,
		InvocationID: a.InvocationID,
		CallID:       a.CallID,
	}
}

// ToolDefinition returns the byte-stable ask_user function tool definition.
func ToolDefinition() publictool.Definition {
	parameters, _ := json.Marshal(map[string]any{
		"type": "object", "properties": map[string]any{
			"questions": map[string]any{"type": "array", "minItems": 1, "description": "Prefer 1 and do not exceed 3 questions.", "items": map[string]any{
				"type": "object", "properties": map[string]any{
					"id":       map[string]any{"type": "string", "description": "Unique stable ID within this batch."},
					"question": map[string]any{"type": "string", "description": "One concise question for the user."},
					"options": map[string]any{"type": "array", "description": "Provide 2-3 mutually exclusive choices. Put the recommended option first and set recommended: true on it. Do not include an \"Other\" option; the client adds a free-form answer automatically.", "items": map[string]any{"type": "object", "properties": map[string]any{
						"label":       map[string]any{"type": "string", "description": "User-facing label (1-5 words)."},
						"description": map[string]any{"type": "string", "description": "A brief phrase that distinguishes this option and explains its impact or tradeoff."},
						"recommended": map[string]any{"type": "boolean", "description": "Optional: whether this is the recommended default choice; the UI preselects it."},
					}, "required": []string{"label", "description"}, "additionalProperties": false}},
				}, "required": []string{"id", "question", "options"}, "additionalProperties": false}},
		}, "required": []string{"questions"}, "additionalProperties": false,
	})
	strict := true
	return publictool.Definition{
		Name: ToolName,
		Description: "Ask the user for clarification or decisions when needed to proceed. Use this instead of asking questions in plain text. " +
			"In Plan mode, call it before presenting a plan when the request is vague, ambiguous, or conflicts with what you found or earlier user direction; " +
			"when exploration or planning surfaces a new decision, tradeoff, risk, or requirement the user must own; or when a high-impact choice cannot be resolved by inspection.",
		Parameters: parameters,
		Strict:     &strict,
	}
}

// ParseQuestions decodes and validates an ask_user argument JSON object.
func ParseQuestions(arguments json.RawMessage) ([]QuestionItem, error) {
	decoder := json.NewDecoder(strings.NewReader(string(arguments)))
	decoder.DisallowUnknownFields()
	var input struct {
		Questions []QuestionItem `json:"questions"`
	}
	if err := decoder.Decode(&input); err != nil {
		return nil, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, errors.New("expected one JSON object")
	}
	if len(input.Questions) == 0 {
		return nil, errors.New("questions must not be empty")
	}
	seen := map[string]bool{}
	for i := range input.Questions {
		q := &input.Questions[i]
		q.ID = strings.TrimSpace(q.ID)
		q.Question = strings.TrimSpace(q.Question)
		if q.ID == "" || q.Question == "" || seen[q.ID] {
			return nil, errors.New("questions require unique IDs and nonempty text")
		}
		seen[q.ID] = true
		for j := range q.Options {
			o := &q.Options[j]
			o.Label = strings.TrimSpace(o.Label)
			o.Description = strings.TrimSpace(o.Description)
			if o.Label == "" {
				return nil, errors.New("answer options must not be empty")
			}
		}
		recommended := 0
		for _, option := range q.Options {
			if option.Recommended {
				recommended++
			}
		}
		if recommended > 1 {
			return nil, errors.New("answer options may have at most one recommendation")
		}
	}
	return input.Questions, nil
}

// ValidateAnswers verifies every question is answered once, nonempty, and in order.
func ValidateAnswers(questions []QuestionItem, answers []QuestionResponse) error {
	if len(answers) != len(questions) || len(questions) == 0 {
		return errors.New("answer every question exactly once")
	}
	for i, q := range questions {
		if answers[i].QuestionID != q.ID || strings.TrimSpace(answers[i].Answer) == "" {
			return errors.New("answers must be nonempty and in question order")
		}
	}
	return nil
}

// Tool implements ask_user by returning a generic tool.SuspendError.
type Tool struct{}

func (Tool) Definition() publictool.Definition { return ToolDefinition() }

func (Tool) Run(ctx context.Context, args json.RawMessage) publictool.Result {
	questions, err := ParseQuestions(args)
	if err != nil {
		return publictool.Result{Err: err}
	}
	metadata, err := json.Marshal(questions)
	if err != nil {
		return publictool.Result{Err: err}
	}
	identity := publictool.CallIdentityFromContext(ctx)
	waitID := identity.InvocationID
	if waitID == "" {
		waitID = WaitKind
	}
	return publictool.Result{
		Err: &publictool.SuspendError{
			WaitID:    waitID,
			Kind:      WaitKind,
			Reason:    "waiting for user response",
			Metadata:  metadata,
			PauseTurn: true,
		},
	}
}

// Registration returns the standard tool.Registration for ask_user.
func Registration() publictool.Registration {
	return publictool.Registration{
		Tool: Tool{},
		Metadata: publictool.Metadata{
			Category:        publictool.Category{Name: "workflow", Description: "Ask the user clarifying questions."},
			PermissionClass: publictool.PermissionSessionControl,
			ReadOnly:        false,
			AlwaysVisible:   true,
		},
	}
}

// Manager persists unsubmitted ask_user drafts in storage.DocumentStore.
type Manager struct {
	docs storage.DocumentStore
}

// NewManager creates an ask_user draft manager backed by docs.
func NewManager(docs storage.DocumentStore) *Manager {
	return &Manager{docs: docs}
}

func draftKey(key WaitKey) string {
	return key.RunID + ":" + key.InvocationID + ":" + key.CallID
}

// SaveDraft persists draft without resuming the suspended turn.
func (m *Manager) SaveDraft(ctx context.Context, sessionID string, key WaitKey, draft Draft) error {
	if m == nil || m.docs == nil {
		return errors.New("askuser document store is unavailable")
	}
	payload, err := json.Marshal(draft)
	if err != nil {
		return err
	}
	return m.SaveDraftPayload(ctx, sessionID, key, payload)
}

// SaveDraftPayload persists an opaque JSON draft payload.
func (m *Manager) SaveDraftPayload(ctx context.Context, sessionID string, key WaitKey, payload []byte) error {
	if m == nil || m.docs == nil {
		return errors.New("askuser document store is unavailable")
	}
	if !json.Valid(payload) {
		return errors.New("question draft payload must be valid JSON")
	}
	k := draftKey(key)
	_, _, err := m.docs.MutateDocument(ctx, sessionID, DraftNamespace, k, "", func(current *storage.Document) (*storage.Document, error) {
		version := int64(1)
		if current != nil {
			version = current.Version + 1
		}
		return &storage.Document{
			SessionID: sessionID,
			Namespace: DraftNamespace,
			Key:       k,
			Version:   version,
			Data:      append(json.RawMessage(nil), payload...),
		}, nil
	}, nil)
	return err
}

// GetDraft loads a persisted draft for key, if present.
func (m *Manager) GetDraft(ctx context.Context, sessionID string, key WaitKey) (json.RawMessage, bool, error) {
	if m == nil || m.docs == nil {
		return nil, false, nil
	}
	doc, ok, err := m.docs.GetDocument(ctx, sessionID, DraftNamespace, draftKey(key))
	if err != nil || !ok {
		return nil, ok, err
	}
	return doc.Data, true, nil
}

// DeleteDraft clears drafts for the session's ask_user namespace.
func (m *Manager) DeleteDraft(ctx context.Context, sessionID string, key WaitKey) error {
	if m == nil || m.docs == nil {
		return nil
	}
	k := draftKey(key)
	_, _, err := m.docs.MutateDocument(ctx, sessionID, DraftNamespace, k, "", func(_ *storage.Document) (*storage.Document, error) {
		return nil, nil
	}, nil)
	return err
}

// WaitHost abstracts the Core methods used by Manager.Pending, SaveDraftChecked, and Resolve.
type WaitHost interface {
	PendingExternalWaits(ctx context.Context, sessionID string) ([]core.ExternalWaitInfo, error)
	CompleteExternalWaitWithPermissionLimit(ctx context.Context, sessionID, waitID string, result core.ExternalWaitResult, permissionLimit core.PermissionMode) error
}

// Pending returns the active ask_user request for sessionID, attaching any saved draft.
func (m *Manager) Pending(ctx context.Context, host WaitHost, sessionID string) (*Request, error) {
	waits, err := host.PendingExternalWaits(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	for _, w := range waits {
		req, ok := RequestFromExternalWait(w)
		if !ok {
			continue
		}
		if m != nil && m.docs != nil {
			key := WaitKey{ExecutionID: req.ExecutionID, RunID: req.RunID, InvocationID: req.InvocationID, CallID: req.CallID}
			if raw, found, draftErr := m.GetDraft(ctx, sessionID, key); draftErr == nil && found && len(raw) > 0 {
				req.DraftPayload = append(json.RawMessage(nil), raw...)
				var parsed Draft
				if json.Unmarshal(raw, &parsed) == nil {
					req.Draft = &parsed
				}
			}
		}
		return &req, nil
	}
	return nil, nil
}

// Resolve validates answer against the pending ask_user wait, clears its draft,
// and completes the underlying external wait in core.
func (m *Manager) Resolve(ctx context.Context, host WaitHost, sessionID string, answer Answer, permissionLimit core.PermissionMode) error {
	if host == nil || ctx == nil || sessionID == "" {
		return errors.New("wait host, context, and session id are required")
	}
	if answer.ExecutionID == "" || answer.RunID == "" || answer.InvocationID == "" || answer.CallID == "" {
		return errors.New("exact user question wait identity is required")
	}
	waits, err := host.PendingExternalWaits(ctx, sessionID)
	if err != nil {
		return err
	}
	var matched *Request
	var matchedWaitID string
	for _, w := range waits {
		req, ok := RequestFromExternalWait(w)
		if !ok {
			continue
		}
		if req.ExecutionID == answer.ExecutionID && req.RunID == answer.RunID && req.InvocationID == answer.InvocationID && req.CallID == answer.CallID {
			matched = &req
			matchedWaitID = w.ID
			break
		}
	}
	if matched == nil {
		return errors.New("user question is stale or no longer pending in this session")
	}
	if err := ValidateAnswers(matched.Questions, answer.Answers); err != nil {
		return err
	}
	encoded, err := json.Marshal(answer.Answers)
	if err != nil {
		return err
	}
	if m != nil && m.docs != nil {
		if err := m.DeleteDraft(ctx, sessionID, WaitKeyFromAnswer(answer)); err != nil {
			return err
		}
	}
	return host.CompleteExternalWaitWithPermissionLimit(ctx, sessionID, matchedWaitID, core.ExternalWaitResult{
		Output: string(encoded),
	}, permissionLimit)
}

// SaveDraftChecked validates wait identity and unknown question IDs before persisting.
func (m *Manager) SaveDraftChecked(ctx context.Context, host WaitHost, sessionID string, wait Answer, draft Draft) error {
	if m == nil || m.docs == nil {
		return errors.New("askuser document store is unavailable")
	}
	if host != nil {
		req, err := m.Pending(ctx, host, sessionID)
		if err != nil {
			return err
		}
		if req == nil || req.ExecutionID != wait.ExecutionID || req.RunID != wait.RunID || req.InvocationID != wait.InvocationID || req.CallID != wait.CallID {
			return errors.New("question draft belongs to a stale wait")
		}
		if len(req.Questions) > 0 {
			ids := make(map[string]struct{}, len(req.Questions))
			for _, item := range req.Questions {
				ids[item.ID] = struct{}{}
			}
			for _, r := range draft.Responses {
				if r.QuestionID != "" {
					if _, ok := ids[r.QuestionID]; !ok {
						return errors.New("invalid question draft: unknown question id")
					}
				}
			}
		}
	}
	return m.SaveDraft(ctx, sessionID, WaitKeyFromAnswer(wait), draft)
}

// SaveDraftPayloadChecked validates wait identity before persisting raw JSON.
func (m *Manager) SaveDraftPayloadChecked(ctx context.Context, host WaitHost, sessionID string, wait Answer, payload []byte) error {
	if m == nil || m.docs == nil {
		return errors.New("askuser document store is unavailable")
	}
	if host != nil {
		req, err := m.Pending(ctx, host, sessionID)
		if err != nil {
			return err
		}
		if req == nil || req.ExecutionID != wait.ExecutionID || req.RunID != wait.RunID || req.InvocationID != wait.InvocationID || req.CallID != wait.CallID {
			return errors.New("question draft belongs to a stale wait")
		}
	}
	return m.SaveDraftPayload(ctx, sessionID, WaitKeyFromAnswer(wait), payload)
}
