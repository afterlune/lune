package plan

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/afterlune/lune/core"
	publicmodel "github.com/afterlune/lune/core/model"
	"github.com/afterlune/lune/core/permissions"
	"github.com/afterlune/lune/core/storage"
	publictool "github.com/afterlune/lune/core/tool"
)

var reMarkdownCode = regexp.MustCompile("(?s)```.*?```|`[^`\n]+`")

var (
	// ErrPlanUnavailable means the source execution did not complete with a valid plan.
	ErrPlanUnavailable = errors.New("completed execution has no proposed plan")
	// ErrPlanOutdated means a newer turn has replaced the plan in its source session.
	ErrPlanOutdated = errors.New("proposed plan is no longer the latest session result")
)

const (
	openTag        = "<proposed_plan>"
	closeTag       = "</proposed_plan>"
	compatCloseTag = "<proposed_plan_end/>"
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
	Mode            ImplementationMode
	PermissionMode  core.PermissionMode
	PermissionLimit core.PermissionMode
	Authorization   publictool.PlanAuthorization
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
	CreateSessionWithSettings(ctx context.Context, metadata json.RawMessage, settings core.SessionSettings) (core.Session, error)
	DeleteSession(ctx context.Context, sessionID string) error
	SubmitTurn(ctx context.Context, sessionID string, request core.TurnRequest, mode core.SubmissionMode) (core.TurnSubmission, error)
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
	canonical := strings.Index(text, closeTag)
	compat := strings.Index(text, compatCloseTag)
	switch {
	case canonical < 0 && compat < 0:
		return -1, 0
	case canonical < 0:
		return compat, len(compatCloseTag)
	case compat < 0:
		return canonical, len(closeTag)
	case canonical < compat:
		return canonical, len(closeTag)
	default:
		return compat, len(compatCloseTag)
	}
}

// ValidateAuthorization validates and canonicalizes path grants, tools, and
// approved high-risk commands for plan execution.
func ValidateAuthorization(authorization publictool.PlanAuthorization) (publictool.PlanAuthorization, error) {
	validated := authorization
	validated.Paths = append([]publictool.PathGrant(nil), authorization.Paths...)
	validated.AllowedTools = append([]string(nil), authorization.AllowedTools...)
	validated.ApprovedHighRiskCommands = append([]string(nil), authorization.ApprovedHighRiskCommands...)
	for index, grant := range validated.Paths {
		if grant.Access != publictool.PathRead && grant.Access != publictool.PathReadWrite {
			return publictool.PlanAuthorization{}, fmt.Errorf("path grant %d has unsupported access %q", index, grant.Access)
		}
		if !filepath.IsAbs(grant.Path) {
			return publictool.PlanAuthorization{}, fmt.Errorf("path grant %d must use an absolute path", index)
		}
		resolved, err := filepath.EvalSymlinks(grant.Path)
		if err != nil {
			return publictool.PlanAuthorization{}, fmt.Errorf("resolve approved path %q: %w", grant.Path, err)
		}
		if _, err := os.Stat(resolved); err != nil {
			return publictool.PlanAuthorization{}, fmt.Errorf("inspect approved path %q: %w", grant.Path, err)
		}
		validated.Paths[index].Path = resolved
	}
	for index, command := range validated.ApprovedHighRiskCommands {
		command = strings.TrimSpace(command)
		if command == "" {
			return publictool.PlanAuthorization{}, fmt.Errorf("approved high-risk command %d must not be empty", index)
		}
		validated.ApprovedHighRiskCommands[index] = command
	}
	for index, name := range validated.AllowedTools {
		name = strings.TrimSpace(name)
		if name == "" {
			return publictool.PlanAuthorization{}, fmt.Errorf("approved tool %d must not be empty", index)
		}
		validated.AllowedTools[index] = name
	}
	return validated, nil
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
	plan, source, err := validatePlanSource(ctx, host, sessionID, sourceExecutionID)
	if err != nil {
		return Implementation{}, err
	}
	authorization, err := ValidateAuthorization(options.Authorization)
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
	targetSessionID := sessionID
	inputText := "Implement the plan under the active permission mode. Use the normal approval flow whenever an action requires permission."
	if mode == ImplementNewContext {
		inputText = "Implement the following plan under the active permission mode. Treat it as the complete task context; do not assume access to the previous conversation. Use the normal approval flow whenever an action requires permission.\n\n" + plan.Text
	}
	input, err := core.NewTaskInput(inputText)
	if err != nil {
		return Implementation{}, err
	}
	if mode == ImplementNewContext {
		target, err := host.CreateSessionWithSettings(ctx, json.RawMessage("null"), source.Settings)
		if err != nil {
			return Implementation{}, err
		}
		targetSessionID = target.ID
	}
	var submissionID string
	var digest []byte
	if mode == ImplementSameContext {
		submissionID = "implement-plan:" + sourceExecutionID
		sum := sha256.Sum256([]byte(plan.Text))
		digest = sum[:]
	}
	submission, err := host.SubmitTurn(ctx, targetSessionID, core.TurnRequest{
		Input:             input,
		PermissionMode:    executionPermission,
		PermissionLimit:   options.PermissionLimit,
		PlanAuthorization: authorization,
		SubmissionID:      submissionID,
		SubmissionDigest:  digest,
	}, core.StartIfIdle)
	if err != nil {
		if targetSessionID != sessionID {
			if deleteErr := host.DeleteSession(context.Background(), targetSessionID); deleteErr != nil {
				err = errors.Join(err, fmt.Errorf("remove unused plan session: %w", deleteErr))
			}
		}
		return Implementation{}, err
	}
	return Implementation{SessionID: targetSessionID, Submission: submission}, nil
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
