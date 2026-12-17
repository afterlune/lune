package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	profiles "github.com/afterlune/lune/core/permissions"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/afterlune/lune/core/internal/model"
	publictool "github.com/afterlune/lune/core/tool"
)

// PermissionMode controls how registered tools are authorized.
type PermissionMode string

const (
	PermissionModeReadOnly   PermissionMode = "read-only"
	PermissionModeWorkspace  PermissionMode = "workspace"
	PermissionModeAuto       PermissionMode = "auto"
	PermissionModeFullAccess PermissionMode = "full-access"
)

// PermissionModes returns the supported permission modes in UI order.
func PermissionModes() []PermissionMode {
	return []PermissionMode{
		PermissionModeReadOnly,
		PermissionModeWorkspace,
		PermissionModeAuto,
		PermissionModeFullAccess,
	}
}

// PermissionModeDescription returns the user-facing explanation for a mode.
func PermissionModeDescription(mode PermissionMode) string {
	switch mode {
	case PermissionModeReadOnly:
		return "Read files and run isolated read-only commands; block writes and network tools"
	case PermissionModeWorkspace:
		return "Read host files and edit the workspace. Ask for network access or external edits."
	case PermissionModeAuto:
		return "Read host files and edit the workspace. Auto-review network access and external edits."
	case PermissionModeFullAccess:
		return "Allow registered tools and current-user files without prompts; extremely dangerous commands remain blocked"
	default:
		return ""
	}
}

// AutoReviewDecision is the model's structured verdict for an auto-review check.
type AutoReviewDecision string

const (
	AutoReviewApprove AutoReviewDecision = "approve"
	AutoReviewAskUser AutoReviewDecision = "ask_user"
)

// AutoReviewResult contains the structured decision and rationale from the auto-review model.
type AutoReviewResult struct {
	Decision AutoReviewDecision `json:"decision"`
	Reason   string             `json:"reason"`
}

// PermissionRequest contains the exact tool input shown before one-time approval.
type PermissionRequest struct {
	profileName                  string
	Tool                         string
	AgentID                      string
	Arguments                    json.RawMessage
	Metadata                     model.ToolMetadata
	PathGrant                    *publictool.PathGrant
	AutoReviewReason             string
	Fingerprint                  string
	RequireExplicitConfirmation  bool
	PlanSandboxUnavailableReason string
	ordinaryHostRead             bool
	offlineCommand               bool
	networkCommand               bool
}

// ApprovalDecision aliases publictool.ApprovalDecision
type ApprovalDecision = publictool.ApprovalDecision

const (
	ApprovalAllowOnce    = publictool.ApprovalAllowOnce
	ApprovalAllowSession = publictool.ApprovalAllowSession
	ApprovalDeny         = publictool.ApprovalDeny
)

// PermissionApprovalHandler asks the user to allow one tool call (boolean backward-compatibility).
type PermissionApprovalHandler func(context.Context, PermissionRequest) bool

// PermissionApprovalDecisionHandler asks the user for an explicit decision (AllowOnce, AllowSession, Deny).
type PermissionApprovalDecisionHandler func(context.Context, PermissionRequest) ApprovalDecision

// PermissionAutoReviewHandler evaluates whether a tool request is safe to execute without user prompt.
type PermissionAutoReviewHandler func(context.Context, PermissionRequest) (AutoReviewResult, error)

type permissionModeContextKey struct{}
type planModeContextKey struct{}
type durableApprovalContextKey struct{}
type preapprovedRequestContextKey struct{}

// ApprovalRequiredError signals that execution must suspend at a durable
// approval continuation rather than blocking inside the tool call.
type ApprovalRequiredError struct {
	Request PermissionRequest
}

func (e *ApprovalRequiredError) Error() string {
	if e == nil || e.Request.Tool == "" {
		return "tool approval required"
	}
	return fmt.Sprintf("tool %q requires approval", e.Request.Tool)
}

// PreapprovedRequest records a resolved durable approval decision for a single
// resumed tool invocation.
type PreapprovedRequest struct {
	Decision    ApprovalDecision
	Tool        string
	Arguments   json.RawMessage
	Fingerprint string
	PathGrant   *publictool.PathGrant
}

// WithDurableApproval configures whether authorization suspends via
// ApprovalRequiredError instead of blocking in-memory on a handler.
func WithDurableApproval(ctx context.Context, enabled bool) context.Context {
	if ctx == nil || !enabled {
		return ctx
	}
	return context.WithValue(ctx, durableApprovalContextKey{}, true)
}

// DurableApprovalFromContext reports whether durable approval suspension is active.
func DurableApprovalFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	enabled, _ := ctx.Value(durableApprovalContextKey{}).(bool)
	return enabled
}

// WithPreapprovedRequest binds a resolved durable approval decision to ctx.
func WithPreapprovedRequest(ctx context.Context, request PreapprovedRequest) context.Context {
	if ctx == nil || request.Tool == "" {
		return ctx
	}
	return context.WithValue(ctx, preapprovedRequestContextKey{}, request)
}

// PreapprovedRequestFromContext returns any resolved approval bound to ctx.
func PreapprovedRequestFromContext(ctx context.Context) (PreapprovedRequest, bool) {
	if ctx == nil {
		return PreapprovedRequest{}, false
	}
	request, ok := ctx.Value(preapprovedRequestContextKey{}).(PreapprovedRequest)
	return request, ok
}

// WithPermissionMode scopes an execution-only permission override to a tool call.
// An empty mode leaves the registry's active mode in effect.
func WithPermissionMode(ctx context.Context, mode string) context.Context {
	if ctx == nil || mode == "" {
		return ctx
	}
	return context.WithValue(ctx, permissionModeContextKey{}, PermissionMode(mode))
}

func permissionModeFromContext(ctx context.Context) (PermissionMode, bool) {
	if ctx == nil {
		return "", false
	}
	mode, ok := ctx.Value(permissionModeContextKey{}).(PermissionMode)
	return mode, ok
}

func PermissionModeFromContext(ctx context.Context) PermissionMode {
	mode, _ := permissionModeFromContext(ctx)
	return mode
}

func restrictCredentialReads(ctx context.Context) bool {
	return PlanModeFromContext(ctx) || PermissionModeFromContext(ctx) != PermissionModeFullAccess
}

// WithPlanMode marks whether a tool call executes under Plan mode's read-only constraint.
func WithPlanMode(ctx context.Context, enabled bool) context.Context {
	if ctx == nil || !enabled {
		return ctx
	}
	return context.WithValue(ctx, planModeContextKey{}, true)
}

// PlanModeFromContext reports whether Plan mode's read-only constraint is active.
func PlanModeFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	enabled, _ := ctx.Value(planModeContextKey{}).(bool)
	return enabled || PermissionModeFromContext(ctx) == PermissionModeReadOnly
}

type permissionDisposition uint8

const (
	permissionAllowed permissionDisposition = iota
	permissionNeedsApproval
	permissionDenied
)

type permissionSettings struct {
	provider        profiles.Provider
	mu              sync.RWMutex
	mode            PermissionMode
	approve         PermissionApprovalHandler
	approveDecision PermissionApprovalDecisionHandler
	autoReview      PermissionAutoReviewHandler
	customPolicy    publictool.PermissionPolicy
}

func newPermissionSettings(mode PermissionMode) *permissionSettings {
	return &permissionSettings{mode: mode, provider: profiles.Default{}}
}

func (p *permissionSettings) modeValue() PermissionMode {
	if p == nil {
		return PermissionModeFullAccess
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.mode
}

func (p *permissionSettings) setMode(mode PermissionMode) error {
	if p == nil {
		return errors.New("permission settings are unavailable")
	}
	if _, ok := p.provider.Resolve(string(mode)); !ok {
		return fmt.Errorf("unknown permission mode %q", mode)
	}
	p.mu.Lock()
	p.mode = mode
	p.mu.Unlock()
	return nil
}

func (p *permissionSettings) setApprovalHandler(handler PermissionApprovalHandler) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.approve = handler
	p.mu.Unlock()
}

func (p *permissionSettings) setAutoReviewHandler(handler PermissionAutoReviewHandler) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.autoReview = handler
	p.mu.Unlock()
}

func (p *permissionSettings) setCustomPolicy(policy publictool.PermissionPolicy) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.customPolicy = policy
	p.mu.Unlock()
}

func (p *permissionSettings) customPolicyValue() publictool.PermissionPolicy {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	policy := p.customPolicy
	p.mu.RUnlock()
	return policy
}

func (p *permissionSettings) hasCustomPolicy() bool {
	return p.customPolicyValue() != nil
}

type permissionStaticOutcome int

const (
	permissionStaticAllow permissionStaticOutcome = iota
	permissionStaticDeny
	permissionStaticNeedsApproval
	permissionStaticNeedsCustomPolicy
)

type permissionStaticEvaluation struct {
	mode                   PermissionMode
	approve                PermissionApprovalHandler
	approveDecision        PermissionApprovalDecisionHandler
	autoReview             PermissionAutoReviewHandler
	customPolicy           publictool.PermissionPolicy
	disposition            permissionDisposition
	planMode               bool
	planWriteDenied        bool
	planDestructiveDenied  bool
	planSandboxUnavailable bool
	planApproved           bool
	sessionApproved        bool
	pathNeedsApproval      bool
	planSandboxedCommand   bool
	operationNeedsApproval bool
	defaultDecision        publictool.PermissionDecisionKind
	outcome                permissionStaticOutcome
}

func (p *permissionSettings) evaluateStatic(ctx context.Context, request PermissionRequest) permissionStaticEvaluation {
	mode, approve, approveDecision, autoReview, customPolicy, disposition := p.policy(request.Metadata)
	if override, ok := permissionModeFromContext(ctx); ok {
		mode = override
		disposition = permissionPolicy(mode, request.Metadata.PermissionClass)
	}
	if _, builtin := p.provider.(profiles.Default); !builtin && p.provider != nil {
		customPolicy = providerPolicy{p.provider, customPolicy}
	}
	if mode == PermissionModeReadOnly && request.Metadata.PermissionClass == model.ToolPermissionCommand && publictool.PlanReadOnlyShell(ctx) && request.PlanSandboxUnavailableReason == "" {
		disposition = permissionAllowed
	}
	planMode := PlanModeFromContext(ctx)
	planWriteDenied := planMode && request.Metadata.PermissionClass == model.ToolPermissionWorkspaceWrite
	planDestructiveDenied := planMode && request.RequireExplicitConfirmation
	planSandboxUnavailable := planMode && request.PlanSandboxUnavailableReason != ""
	if request.offlineCommand {
		disposition = permissionAllowed
	}
	planApproved := planAuthorizes(ctx, request)
	if request.networkCommand {
		planApproved = publictool.PlanAuthorizationFromContext(ctx).AllowNetwork
	}
	sessionApproved := false
	if store := SessionApprovalStoreFromContext(ctx); store != nil && store.Allows(request.Tool, request.Arguments, request.Fingerprint) {
		sessionApproved = true
	}
	pathNeedsApproval := request.PathGrant != nil && mode != PermissionModeFullAccess && !(request.PathGrant.Access == publictool.PathRead && (mode == PermissionModeReadOnly || request.ordinaryHostRead)) &&
		!PathGrantAllows(publictool.PlanAuthorizationFromContext(ctx).Paths, *request.PathGrant) &&
		!SessionPathGrantStoreFromContext(ctx).Allows(*request.PathGrant)
	planSandboxedCommand := publictool.PlanReadOnlyShell(ctx) &&
		request.Metadata.PermissionClass == model.ToolPermissionCommand &&
		disposition != permissionDenied
	operationNeedsApproval := disposition == permissionNeedsApproval && !planApproved && !sessionApproved && !planSandboxedCommand

	defaultDecision := publictool.PermissionAllow
	if disposition == permissionDenied || planWriteDenied || planDestructiveDenied {
		defaultDecision = publictool.PermissionDeny
	} else if request.RequireExplicitConfirmation || operationNeedsApproval || pathNeedsApproval {
		defaultDecision = publictool.PermissionRequireApproval
	}

	outcome := permissionStaticNeedsApproval
	switch {
	case customPolicy != nil:
		outcome = permissionStaticNeedsCustomPolicy
	case planWriteDenied || planDestructiveDenied || planSandboxUnavailable || disposition == permissionDenied:
		outcome = permissionStaticDeny
	case request.RequireExplicitConfirmation:
		if permissionsAllowsExplicitBypass(ctx, request) {
			outcome = permissionStaticAllow
		}
	case !operationNeedsApproval && !pathNeedsApproval:
		outcome = permissionStaticAllow
	default:
		if preapproved, ok := PreapprovedRequestFromContext(ctx); ok &&
			preapprovedRequestMatches(preapproved, request, pathNeedsApproval) &&
			(preapproved.Decision == ApprovalAllowOnce || preapproved.Decision == ApprovalAllowSession) {
			outcome = permissionStaticAllow
		}
	}

	return permissionStaticEvaluation{
		mode:                   mode,
		approve:                approve,
		approveDecision:        approveDecision,
		autoReview:             autoReview,
		customPolicy:           customPolicy,
		disposition:            disposition,
		planMode:               planMode,
		planWriteDenied:        planWriteDenied,
		planDestructiveDenied:  planDestructiveDenied,
		planSandboxUnavailable: planSandboxUnavailable,
		planApproved:           planApproved,
		sessionApproved:        sessionApproved,
		pathNeedsApproval:      pathNeedsApproval,
		planSandboxedCommand:   planSandboxedCommand,
		operationNeedsApproval: operationNeedsApproval,
		defaultDecision:        defaultDecision,
		outcome:                outcome,
	}
}

func (p *permissionSettings) authorize(ctx context.Context, request PermissionRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	eval := p.evaluateStatic(ctx, request)

	// Stage 2: Host custom Policy (always re-evaluated on every execution, including
	// approval resume; Deny/Error immediately halts, while Allow cannot bypass Plan or
	// mandatory confirmation).
	var (
		hasCustomVerdict bool
		customVerdict    publictool.PermissionVerdict
	)
	if eval.customPolicy != nil {
		var pathGrantCopy *publictool.PathGrant
		if request.PathGrant != nil {
			copyGrant := *request.PathGrant
			pathGrantCopy = &copyGrant
		}
		evalInput := publictool.PermissionEvaluation{
			Mode:            firstNonEmptyString(request.profileName, string(eval.mode)),
			Tool:            request.Tool,
			AgentID:         request.AgentID,
			Arguments:       append(json.RawMessage(nil), request.Arguments...),
			Metadata:        publicMetadata(request.Metadata),
			PathGrant:       pathGrantCopy,
			Fingerprint:     request.Fingerprint,
			CallIdentity:    publictool.CallIdentityFromContext(ctx),
			DefaultDecision: eval.defaultDecision,
			SessionApproved: eval.sessionApproved,
			PlanApproved:    eval.planApproved,
			PathApproved:    !eval.pathNeedsApproval,
		}
		verdict, err := eval.customPolicy.Authorize(ctx, evalInput)
		if err != nil {
			return err
		}
		if verdict.Decision == publictool.PermissionDeny {
			reason := strings.TrimSpace(verdict.Reason)
			if publictool.NoInteractiveDecisions(ctx) {
				if reason == "" {
					reason = fmt.Sprintf("%s is denied by permission policy", request.Tool)
				}
				return &publictool.ExecutionBlockerError{Tool: request.Tool, Reason: reason}
			}
			if reason != "" {
				return fmt.Errorf("permission denied for tool %q: %s", request.Tool, reason)
			}
			return fmt.Errorf("permission denied for tool %q", request.Tool)
		}
		hasCustomVerdict = true
		customVerdict = verdict
	}

	// Stage 3: Plan mode ceiling and built-in mode denials.
	if eval.planWriteDenied {
		reason := fmt.Sprintf("tool %q is disabled in Plan mode: workspace file edits are not allowed while planning", request.Tool)
		if publictool.NoInteractiveDecisions(ctx) {
			return &publictool.ExecutionBlockerError{Tool: request.Tool, Reason: reason}
		}
		return errors.New(reason)
	}
	if eval.planDestructiveDenied {
		reason := strings.TrimSpace(request.AutoReviewReason)
		if reason == "" {
			if eval.mode == PermissionModeReadOnly {
				reason = fmt.Sprintf("tool %q cannot execute irreversible destructive commands in read-only mode", request.Tool)
			} else {
				reason = fmt.Sprintf("tool %q cannot execute irreversible destructive commands in Plan mode", request.Tool)
			}
		}
		if publictool.NoInteractiveDecisions(ctx) {
			return &publictool.ExecutionBlockerError{Tool: request.Tool, Reason: reason}
		}
		return errors.New(reason)
	}
	if eval.planSandboxUnavailable {
		if publictool.NoInteractiveDecisions(ctx) {
			return &publictool.ExecutionBlockerError{Tool: request.Tool, Reason: request.PlanSandboxUnavailableReason}
		}
		return errors.New(request.PlanSandboxUnavailableReason)
	}
	if (eval.customPolicy == nil || eval.mode == PermissionModeReadOnly) && eval.disposition == permissionDenied {
		if publictool.NoInteractiveDecisions(ctx) {
			return &publictool.ExecutionBlockerError{Tool: request.Tool, Reason: fmt.Sprintf("%s is outside the permissions approved for this plan", request.Tool)}
		}
		if eval.mode == PermissionModeReadOnly {
			return fmt.Errorf("tool %q is disabled in read-only mode", request.Tool)
		}
		return fmt.Errorf("unknown permission mode %q", eval.mode)
	}

	// Stage 4: Mandatory human confirmation for irreversible destructive operations.
	// Runs after host policy Deny and Plan/mode denials, and cannot be waived by
	// full-access, model auto-review, session-wide approvals, or custom Allow.
	if request.RequireExplicitConfirmation {
		if !permissionsAllowsExplicitBypass(ctx, request) {
			if publictool.NoInteractiveDecisions(ctx) {
				reason := strings.TrimSpace(request.AutoReviewReason)
				if reason == "" {
					reason = fmt.Sprintf("%s requires explicit interactive confirmation", request.Tool)
				}
				return &publictool.ExecutionBlockerError{Tool: request.Tool, Reason: reason}
			}
			confirmRequest := request
			confirmRequest.RequireExplicitConfirmation = true
			if DurableApprovalFromContext(ctx) {
				return &ApprovalRequiredError{Request: confirmRequest}
			}
			return requestApproval(ctx, eval.approve, eval.approveDecision, confirmRequest)
		}
		return ctx.Err()
	}

	// Stage 5: Normal authorization and auto-review.
	if hasCustomVerdict {
		switch customVerdict.Decision {
		case publictool.PermissionAllow:
			return ctx.Err()
		case publictool.PermissionRequireApproval:
			approvalRequest := request
			if customVerdict.PathGrant != nil {
				copyGrant := *customVerdict.PathGrant
				approvalRequest.PathGrant = &copyGrant
			} else if !eval.pathNeedsApproval {
				approvalRequest.PathGrant = nil
			}
			if reason := strings.TrimSpace(customVerdict.Reason); reason != "" {
				approvalRequest.AutoReviewReason = reason
			}
			if preapproved, ok := PreapprovedRequestFromContext(ctx); ok &&
				preapprovedRequestMatches(preapproved, approvalRequest, approvalRequest.PathGrant != nil) {
				if preapproved.Decision == ApprovalAllowOnce || preapproved.Decision == ApprovalAllowSession {
					return ctx.Err()
				}
			}
			if publictool.NoInteractiveDecisions(ctx) {
				reason := strings.TrimSpace(customVerdict.Reason)
				if reason == "" {
					reason = fmt.Sprintf("%s requires approval that was not included in the execution plan", request.Tool)
				}
				return &publictool.ExecutionBlockerError{Tool: request.Tool, Reason: reason}
			}
			if DurableApprovalFromContext(ctx) {
				return &ApprovalRequiredError{Request: approvalRequest}
			}
			return requestApproval(ctx, eval.approve, eval.approveDecision, approvalRequest)
		default:
			return fmt.Errorf("invalid permission verdict %q for tool %q", customVerdict.Decision, request.Tool)
		}
	}

	if !eval.operationNeedsApproval && !eval.pathNeedsApproval {
		return ctx.Err()
	}
	if publictool.NoInteractiveDecisions(ctx) {
		reason := fmt.Sprintf("%s requires approval that was not included in the execution plan", request.Tool)
		if eval.pathNeedsApproval {
			access := "read"
			if request.PathGrant.Access == publictool.PathReadWrite {
				access = "read/write"
			}
			reason = fmt.Sprintf("%s access to %q was not included in the execution plan", access, request.PathGrant.Path)
		}
		return &publictool.ExecutionBlockerError{Tool: request.Tool, Reason: reason}
	}
	approvalRequest := request
	if !eval.pathNeedsApproval {
		approvalRequest.PathGrant = nil
	}
	if preapproved, ok := PreapprovedRequestFromContext(ctx); ok && preapprovedRequestMatches(preapproved, approvalRequest, eval.pathNeedsApproval) {
		if preapproved.Decision == ApprovalAllowOnce || preapproved.Decision == ApprovalAllowSession {
			return ctx.Err()
		}
	}

	// In auto mode, try model auto-review first for classified tools.
	// Unclassified tools always require explicit interactive approval.
	if eval.mode == PermissionModeAuto && eval.autoReview != nil && request.Metadata.PermissionClass.Valid() {
		res, err := eval.autoReview(ctx, approvalRequest)
		if err == nil && res.Decision == AutoReviewApprove {
			// Auto-review approves THIS invocation only. It NEVER automatically forms session-wide approvals or persistent directory grants.
			return nil
		}
		if res.Reason != "" {
			approvalRequest.AutoReviewReason = res.Reason
		}
	}

	if DurableApprovalFromContext(ctx) {
		return &ApprovalRequiredError{Request: approvalRequest}
	}

	return requestApproval(ctx, eval.approve, eval.approveDecision, approvalRequest)
}

func preapprovedRequestMatches(preapproved PreapprovedRequest, request PermissionRequest, pathNeedsApproval bool) bool {
	if preapproved.Tool != request.Tool || preapproved.Fingerprint != request.Fingerprint {
		return false
	}
	if NormalizeArguments(preapproved.Arguments) != NormalizeArguments(request.Arguments) {
		return false
	}
	if !pathNeedsApproval {
		return true
	}
	if preapproved.PathGrant == nil || request.PathGrant == nil {
		return false
	}
	return preapproved.PathGrant.Access == request.PathGrant.Access &&
		filepath.Clean(preapproved.PathGrant.Path) == filepath.Clean(request.PathGrant.Path)
}

func permissionsAllowsExplicitBypass(ctx context.Context, request PermissionRequest) bool {
	preapproved, ok := PreapprovedRequestFromContext(ctx)
	if !ok || !preapprovedRequestMatches(preapproved, request, false) {
		return false
	}
	return preapproved.Decision == ApprovalAllowOnce || preapproved.Decision == ApprovalAllowSession
}

func planAuthorizes(ctx context.Context, request PermissionRequest) bool {
	authorization := publictool.PlanAuthorizationFromContext(ctx)
	if slices.Contains(authorization.AllowedTools, request.Tool) {
		return true
	}
	return request.Metadata.PermissionClass == model.ToolPermissionNetwork && authorization.AllowNetwork
}

func permissionModeFromRegistry(ctx context.Context, permissions *permissionSettings, metadata model.ToolMetadata) PermissionMode {
	if mode, ok := permissionModeFromContext(ctx); ok {
		return mode
	}
	if permissions == nil {
		return PermissionModeFullAccess
	}
	mode, _, _, _, _, _ := permissions.policy(metadata)
	return mode
}

func (p *permissionSettings) setApprovalDecisionHandler(handler PermissionApprovalDecisionHandler) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.approveDecision = handler
	p.mu.Unlock()
}

func (p *permissionSettings) policy(metadata model.ToolMetadata) (PermissionMode, PermissionApprovalHandler, PermissionApprovalDecisionHandler, PermissionAutoReviewHandler, publictool.PermissionPolicy, permissionDisposition) {
	if p == nil {
		return PermissionModeFullAccess, nil, nil, nil, nil, permissionAllowed
	}
	p.mu.RLock()
	mode, approve, approveDecision, autoReview, customPolicy := p.mode, p.approve, p.approveDecision, p.autoReview, p.customPolicy
	p.mu.RUnlock()
	return mode, approve, approveDecision, autoReview, customPolicy, permissionPolicy(mode, metadata.PermissionClass)
}

func permissionPolicy(mode PermissionMode, class model.ToolPermissionClass) permissionDisposition {
	if class == model.ToolPermissionSessionControl && (mode == PermissionModeReadOnly || mode == PermissionModeWorkspace || mode == PermissionModeAuto || mode == PermissionModeFullAccess) {
		return permissionAllowed
	}
	switch mode {
	case PermissionModeReadOnly:
		switch class {
		case model.ToolPermissionWorkspaceRead:
			return permissionAllowed
		case model.ToolPermissionCommand, model.ToolPermissionWorkspaceWrite, model.ToolPermissionNetwork:
			return permissionDenied
		default:
			// Unclassified tools prompt for approval
			return permissionNeedsApproval
		}
	case PermissionModeWorkspace:
		switch class {
		case model.ToolPermissionWorkspaceRead, model.ToolPermissionWorkspaceWrite:
			return permissionAllowed
		case model.ToolPermissionCommand, model.ToolPermissionNetwork:
			return permissionNeedsApproval
		default:
			// Unclassified tools prompt for approval
			return permissionNeedsApproval
		}
	case PermissionModeAuto:
		switch class {
		case model.ToolPermissionWorkspaceRead, model.ToolPermissionWorkspaceWrite:
			return permissionAllowed
		case model.ToolPermissionCommand, model.ToolPermissionNetwork:
			return permissionNeedsApproval
		default:
			// Unclassified tools prompt for approval (requires interactive approval)
			return permissionNeedsApproval
		}
	case PermissionModeFullAccess:
		return permissionAllowed
	default:
		return permissionDenied
	}
}

func requestApproval(ctx context.Context, approve PermissionApprovalHandler, approveDecision PermissionApprovalDecisionHandler, request PermissionRequest) error {
	if approve == nil && approveDecision == nil {
		return fmt.Errorf("tool %q requires approval, but no interactive approval handler is available; use /permissions full-access to allow it without prompting", request.Tool)
	}
	var decision ApprovalDecision
	if approveDecision != nil {
		decision = approveDecision(ctx, request)
	} else {
		if approve(ctx, request) {
			decision = ApprovalAllowSession
		} else {
			decision = ApprovalDeny
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if decision == ApprovalDeny {
		return fmt.Errorf("permission denied for tool %q", request.Tool)
	}
	if decision == ApprovalAllowSession && !request.RequireExplicitConfirmation {
		if store := SessionApprovalStoreFromContext(ctx); store != nil {
			store.Add(publictool.SessionApproval{
				Tool:        request.Tool,
				Arguments:   NormalizeArguments(request.Arguments),
				Fingerprint: request.Fingerprint,
			})
		}
		if request.PathGrant != nil {
			if grantStore := SessionPathGrantStoreFromContext(ctx); grantStore != nil {
				grantStore.Add(*request.PathGrant)
			}
		}
	}
	return ctx.Err()
}

// ComputeExecutionFingerprint describes the boundary a session approval is bound
// to: workspace, permission mode, shell, command toolchains, and whether the OS
// sandbox is active. Network requests are bound by the command arguments.
func ComputeExecutionFingerprint(workspace, permissionMode, shell string, toolchains []string, sandboxDisabled bool) string {
	ws := strings.TrimSpace(workspace)
	if ws == "" {
		ws = "-"
	} else {
		ws = filepath.Clean(ws)
	}
	parts := []string{
		"ws=" + ws,
		"mode=" + permissionMode,
		"shell=" + shell,
		"toolchains=" + strings.Join(toolchains, ","),
		fmt.Sprintf("sandbox=%t", !sandboxDisabled),
	}
	return strings.Join(parts, ";")
}

func (r *Registry) SetPermissionProvider(p profiles.Provider, custom bool) {
	r.permissions.provider = p
	if custom {
		r.permissions.mode = PermissionMode(p.DefaultMode())
	}
}
func (r *Registry) PermissionProvider() profiles.Provider { return r.permissions.provider }
func executionMode(m profiles.Mode) PermissionMode {
	switch {
	case m.Unrestricted:
		return PermissionModeFullAccess
	case !m.WriteWorkspace:
		return PermissionModeReadOnly
	case m.AutoReview:
		return PermissionModeAuto
	default:
		return PermissionModeWorkspace
	}
}

type providerPolicy struct {
	provider profiles.Provider
	legacy   publictool.PermissionPolicy
}

func (p providerPolicy) Authorize(ctx context.Context, e publictool.PermissionEvaluation) (publictool.PermissionVerdict, error) {
	v, err := p.provider.Authorize(ctx, e)
	if err != nil {
		return v, err
	}
	switch v.Decision {
	case publictool.PermissionAllow, publictool.PermissionRequireApproval:
	case publictool.PermissionDeny:
		return v, nil
	default:
		return v, errors.New("permission provider returned invalid decision")
	}
	if p.legacy != nil {
		e.DefaultDecision = v.Decision
		extra, err := p.legacy.Authorize(ctx, e)
		if err != nil || extra.Decision != publictool.PermissionAllow {
			return extra, err
		}
	}
	return v, nil
}
