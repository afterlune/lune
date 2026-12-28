package plan

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/afterlune/lune/app/internal/host"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/permissions"
	"github.com/afterlune/lune/app/internal/host/storage"
)

var reMarkdownCode = regexp.MustCompile("(?s)```.*?```|`[^`\n]+`")

var (
	// ErrPlanUnavailable means the source execution did not complete with a valid plan.
	ErrPlanUnavailable = errors.New("completed execution has no proposed plan")
	// ErrPlanOutdated means a newer turn has replaced the plan in its source session.
	ErrPlanOutdated = errors.New("proposed plan is no longer the latest session result")
)

const (
	openTag  = "<proposed_plan>"
	closeTag = "</proposed_plan>"
)

// ProposedPlan is a complete plan emitted by the model.
type ProposedPlan struct {
	Text string `json:"text"`
}

// ImplementationMode selects the conversation context used to execute a plan.
type ImplementationMode string

const (
	// ImplementSameContext continues the session that produced the plan.
	ImplementSameContext ImplementationMode = "same_context"
	// ImplementNewContext creates a sibling session containing only the plan.
	ImplementNewContext ImplementationMode = "new_context"
)

// ImplementationOptions contains the host's context and execution authorization.
type ImplementationOptions struct {
	SubmissionID    string
	Mode            ImplementationMode
	PermissionMode  core.PermissionMode
	PermissionLimit core.PermissionMode
}

// Implementation identifies the session and queued turn that will execute
// an approved plan.
type Implementation struct {
	SessionID  string              `json:"sessionId"`
	Submission core.TurnSubmission `json:"submission"`
}

// Host abstracts the generic Core methods used by ImplementPlan.
type Host interface {
	GetSession(ctx context.Context, id string) (core.Session, error)
	TurnResult(ctx context.Context, sessionID, executionID string) (storage.TurnResult, bool, error)
	RuntimeEventsAfter(ctx context.Context, sessionID string, cursor int64, limit int) ([]storage.RuntimeEvent, error)
	QueuedTurns(ctx context.Context, sessionID string) ([]storage.QueuedTurn, error)
	IsSessionRunning(sessionID string) bool
	PermissionMode() core.PermissionMode
	PermissionProvider() permissions.Provider
	LookupSubmission(context.Context, string, string, []byte) (core.TurnSubmission, bool, error)
	SubmitDerivedTurn(context.Context, core.Session, core.TurnRequest, core.DerivedTurn) (core.TurnSubmission, error)
}

// Extract recognizes one complete <proposed_plan>...</proposed_plan> block in a
// serialized model response JSON payload.
func Extract(raw json.RawMessage) *ProposedPlan {
	if len(raw) == 0 || !json.Valid(raw) {
		return nil
	}
	var response publicmodel.ModelResponse
	if err := json.Unmarshal(raw, &response); err != nil {
		return nil
	}
	var text strings.Builder
	for _, item := range response.Output {
		message, ok := item.(publicmodel.OutputMessage)
		if !ok || message.Role != "" && message.Role != publicmodel.RoleAssistant {
			continue
		}
		for _, part := range message.Content {
			if output, ok := part.(publicmodel.OutputText); ok {
				text.WriteString(output.Text)
			}
		}
	}
	content := text.String()
	if !strings.Contains(strings.ToLower(content), "proposed_plan") {
		return nil
	}

	var codeTokens []string
	protected := reMarkdownCode.ReplaceAllStringFunc(content, func(m string) string {
		idx := len(codeTokens)
		codeTokens = append(codeTokens, m)
		return "\x00CODE_" + strconv.Itoa(idx) + "\x00"
	})

	start := strings.Index(protected, openTag)
	if start < 0 || strings.Contains(protected[start+len(openTag):], openTag) {
		return nil
	}
	start += len(openTag)
	end, closeLength := closeIndex(protected[start:])
	if end < 0 {
		return nil
	}
	end += start
	if _, extraCloseLength := closeIndex(protected[end+closeLength:]); extraCloseLength > 0 {
		return nil
	}
	planRaw := protected[start:end]
	for idx, token := range codeTokens {
		planRaw = strings.ReplaceAll(planRaw, "\x00CODE_"+strconv.Itoa(idx)+"\x00", token)
	}
	plan := strings.TrimSpace(planRaw)
	if plan == "" {
		return nil
	}
	return &ProposedPlan{Text: plan}
}

func closeIndex(text string) (int, int) {
	index := strings.Index(text, closeTag)
	if index < 0 {
		return -1, 0
	}
	return index, len(closeTag)
}

// SubmissionDigest binds a user action to immutable source identity. Model
// and permission defaults may change after admission and must not change a retry.
func SubmissionDigest(sessionID, executionID string, mode ImplementationMode) []byte {
	raw, _ := json.Marshal([4]string{"implement-plan", sessionID, executionID, string(mode)})
	digest := sha256.Sum256(raw)
	return digest[:]
}

// ImplementPlan validates sourceExecutionID contains the latest completed
// proposed plan for sessionID and submits a follow-up turn to execute it.
func ImplementPlan(ctx context.Context, host Host, sessionID, sourceExecutionID string, options ImplementationOptions) (Implementation, error) {
	if host == nil || ctx == nil || sessionID == "" || sourceExecutionID == "" {
		return Implementation{}, errors.New("plan host, context, session id, and source execution id are required")
	}
	mode := options.Mode
	if mode != ImplementSameContext && mode != ImplementNewContext {
		return Implementation{}, fmt.Errorf("unsupported plan implementation mode %q", mode)
	}
	if strings.TrimSpace(options.SubmissionID) == "" || len(options.SubmissionID) > 128 {
		return Implementation{}, errors.New("valid plan submission ID required")
	}
	digest := SubmissionDigest(sessionID, sourceExecutionID, mode)
	if sub, found, err := host.LookupSubmission(ctx, sessionID, options.SubmissionID, digest); err != nil {
		return Implementation{}, err
	} else if found {
		return Implementation{SessionID: sub.SessionID, Submission: sub}, nil
	}
	plan, source, err := validatePlanSource(ctx, host, sessionID, sourceExecutionID)
	if err != nil {
		return Implementation{}, err
	}
	executionPermission := options.PermissionMode
	if executionPermission == "" {
		executionPermission = host.PermissionMode()
	}
	provider := host.PermissionProvider()
	if _, ok := provider.Resolve(string(executionPermission)); !ok {
		return Implementation{}, fmt.Errorf("invalid permission mode %q", executionPermission)
	}
	if options.PermissionLimit != "" {
		if _, ok := provider.Resolve(string(options.PermissionLimit)); !ok {
			return Implementation{}, fmt.Errorf("invalid permission limit %q", options.PermissionLimit)
		}
		capped, capErr := provider.Restrict(string(executionPermission), string(options.PermissionLimit))
		if capErr != nil {
			return Implementation{}, capErr
		}
		executionPermission = core.PermissionMode(capped)
	}
	inputText := "Implement the plan."
	if mode == ImplementNewContext {
		inputText = "Implement the following plan. This is a new session without the previous conversation.\n\n" + plan.Text
	}
	input, err := core.NewTaskInput(inputText)
	if err != nil {
		return Implementation{}, err
	}
	submission, err := host.SubmitDerivedTurn(ctx, source, core.TurnRequest{
		Input: input, PermissionMode: executionPermission, PermissionLimit: options.PermissionLimit, SubmissionID: options.SubmissionID, SubmissionDigest: digest,
	}, core.DerivedTurn{NewSession: mode == ImplementNewContext})
	if err != nil {
		return Implementation{}, err
	}
	return Implementation{SessionID: submission.SessionID, Submission: submission}, nil
}

func validatePlanSource(ctx context.Context, host Host, sessionID, executionID string) (*ProposedPlan, core.Session, error) {
	stored, found, err := host.TurnResult(ctx, sessionID, executionID)
	if err != nil {
		return nil, core.Session{}, err
	}
	if !found || core.TaskStatus(stored.Status) != core.TaskCompleted {
		return nil, core.Session{}, ErrPlanUnavailable
	}
	plan := Extract(stored.Response)
	if plan == nil {
		return nil, core.Session{}, ErrPlanUnavailable
	}
	source, err := host.GetSession(ctx, sessionID)
	if err != nil {
		return nil, core.Session{}, err
	}
	if host.IsSessionRunning(sessionID) {
		return nil, core.Session{}, core.ErrSessionBusy
	}
	queued, err := host.QueuedTurns(ctx, sessionID)
	if err != nil {
		return nil, core.Session{}, err
	}
	if len(queued) > 0 {
		return nil, core.Session{}, core.ErrSessionBusy
	}

	var latest string
	var cursor int64
	for {
		events, err := host.RuntimeEventsAfter(ctx, sessionID, cursor, 200)
		if err != nil {
			return nil, core.Session{}, err
		}
		for _, event := range events {
			cursor = event.Cursor
			var decoded core.Event
			if err := json.Unmarshal(event.Payload, &decoded); err != nil {
				return nil, core.Session{}, fmt.Errorf("decode session event: %w", err)
			}
			if decoded.Kind == core.EventTaskFinished || decoded.Kind == core.EventTaskDiscarded {
				latest = decoded.ExecutionID
			}
		}
		if len(events) < 200 {
			break
		}
	}
	if latest != executionID {
		return nil, core.Session{}, ErrPlanOutdated
	}
	return plan, source, nil
}
