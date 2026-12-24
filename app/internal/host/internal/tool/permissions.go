package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"github.com/afterlune/lune/app/internal/host/internal/modelruntime"
	profiles "github.com/afterlune/lune/app/internal/host/permissions"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

// PermissionMode controls how registered tools are authorized.
type PermissionMode string

const (
	PermissionModeReadOnly   PermissionMode = "read-only"
	PermissionModeWorkspace  PermissionMode = "workspace"
	PermissionModeFullAccess PermissionMode = "full-access"
)

// PermissionModes returns the supported permission modes in UI order.
func PermissionModes() []PermissionMode {
	var modes []PermissionMode
	for _, m := range (profiles.Default{}).Modes() {
		modes = append(modes, PermissionMode(m.Name))
	}
	return modes
}

func PermissionModeDescription(mode PermissionMode) string {
	m, _ := (profiles.Default{}).Resolve(string(mode))
	return m.Description
}

// PermissionRequest contains the exact tool input shown before one-time approval.
type PermissionRequest struct {
	profileName                 string
	Tool                        string
	AgentID                     string
	Arguments                   json.RawMessage
	Metadata                    modelruntime.ToolMetadata
	PathGrant                   *publictool.PathGrant
	Reason                      string
	Fingerprint                 string
	RequireExplicitConfirmation bool
	ordinaryHostRead            bool
	requireApproval             bool
}

// ApprovalDecision aliases publictool.ApprovalDecision
type ApprovalDecision = publictool.ApprovalDecision

const (
	ApprovalAllowOnce    = publictool.ApprovalAllowOnce
	ApprovalAllowSession = publictool.ApprovalAllowSession
	ApprovalDeny         = publictool.ApprovalDeny
)

// PermissionApprovalDecisionHandler asks the user for an explicit decision (AllowOnce, AllowSession, Deny).
type PermissionApprovalDecisionHandler func(context.Context, PermissionRequest) ApprovalDecision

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
	return publictool.WithPermissionMode(ctx, mode)
}

func permissionModeFromContext(ctx context.Context) (PermissionMode, bool) {
	mode := publictool.PermissionModeFromContext(ctx)
	if mode == "" {
		return "", false
	}
	return PermissionMode(mode), true
}

type resolvedModeKey struct{}

func resolvedMode(ctx context.Context) PermissionMode {
	if ctx != nil {
		if mode, ok := ctx.Value(resolvedModeKey{}).(PermissionMode); ok {
			return mode
		}
	}
	return PermissionModeFromContext(ctx)
}
func PermissionModeFromContext(ctx context.Context) PermissionMode {
	mode, _ := permissionModeFromContext(ctx)
	return mode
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
	approveDecision PermissionApprovalDecisionHandler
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

type permissionStaticOutcome int

const (
	permissionStaticAllow permissionStaticOutcome = iota
	permissionStaticDeny
	permissionStaticNeedsApproval
	permissionStaticNeedsCustomPolicy
)

type permissionStaticEvaluation struct {
	mode                   PermissionMode
	approveDecision        PermissionApprovalDecisionHandler
	customPolicy           publictool.PermissionPolicy
	disposition            permissionDisposition
	sessionApproved        bool
	pathNeedsApproval      bool
	operationNeedsApproval bool
	defaultDecision        publictool.PermissionDecisionKind
	outcome                permissionStaticOutcome
}

func (p *permissionSettings) evaluateStatic(ctx context.Context, request PermissionRequest) permissionStaticEvaluation {
	mode, approveDecision, customPolicy, disposition := p.policy(request.Metadata)
	if override := resolvedMode(ctx); override != "" {
		mode = override
		disposition = permissionPolicy(mode, request.Metadata.PermissionClass)
	}
	if p.provider != nil && !profiles.IsDefault(p.provider) {
		disposition = permissionNeedsApproval
		if mode == PermissionModeReadOnly && (request.Metadata.PermissionClass == modelruntime.ToolPermissionNetwork || request.Metadata.PermissionClass == modelruntime.ToolPermissionWorkspaceWrite) {
			disposition = permissionDenied
		}
		customPolicy = providerPolicy{p.provider, customPolicy}
	}
	sessionApproved := false
	normalizedArguments := normalizeApprovalArguments(ctx, request.Arguments, request.Fingerprint)
	if store := SessionApprovalStoreFromContext(ctx); store != nil && store.allowsNormalized(request.Tool, normalizedArguments, request.Fingerprint) {
		sessionApproved = true
	}
	pathNeedsApproval := request.PathGrant != nil && mode != PermissionModeFullAccess && !(request.PathGrant.Access == publictool.PathRead && (mode == PermissionModeReadOnly || request.ordinaryHostRead)) &&
		!SessionPathGrantStoreFromContext(ctx).Allows(*request.PathGrant)
	operationNeedsApproval := (request.requireApproval || disposition == permissionNeedsApproval) && !sessionApproved

	defaultDecision := publictool.PermissionAllow
	if disposition == permissionDenied {
		defaultDecision = publictool.PermissionDeny
	} else if request.RequireExplicitConfirmation || operationNeedsApproval || pathNeedsApproval {
		defaultDecision = publictool.PermissionRequireApproval
	}

	outcome := permissionStaticNeedsApproval
	passthrough, ok := customPolicy.(publictool.DefaultDecisionPolicy)
	switch {
	case customPolicy != nil && !(ok && passthrough.UsesDefaultDecision(request.Tool)):
		outcome = permissionStaticNeedsCustomPolicy
	case disposition == permissionDenied:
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
		approveDecision:        approveDecision,
		customPolicy:           customPolicy,
		disposition:            disposition,
		sessionApproved:        sessionApproved,
		pathNeedsApproval:      pathNeedsApproval,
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
	// approval resume; Deny/Error immediately halts, while Allow cannot bypass the
	// read-only write/network ceiling or mandatory confirmation).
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

	// Stage 3: built-in mode denials. Read-only always rejects writes and network
	// requests; a host policy may authorize other classes only when the tool itself
	// enforces the required execution constraints.
	readOnlyCeilingDenied := eval.mode == PermissionModeReadOnly && eval.disposition == permissionDenied &&
		(request.Metadata.PermissionClass == modelruntime.ToolPermissionWorkspaceWrite || request.Metadata.PermissionClass == modelruntime.ToolPermissionNetwork)
	if readOnlyCeilingDenied || (eval.customPolicy == nil && eval.disposition == permissionDenied) {
		if publictool.NoInteractiveDecisions(ctx) {
			return &publictool.ExecutionBlockerError{Tool: request.Tool, Reason: fmt.Sprintf("tool %q is outside the current permission mode (%s)", request.Tool, eval.mode)}
		}
		if eval.mode == PermissionModeReadOnly {
			return fmt.Errorf("tool %q is disabled in read-only mode", request.Tool)
		}
		return fmt.Errorf("unknown permission mode %q", eval.mode)
	}

	// Stage 4: Mandatory human confirmation for irreversible destructive operations.
	// Runs after host policy Deny and mode denials, and cannot be waived by
	// full-access, session-wide approvals, or custom Allow.
	if request.RequireExplicitConfirmation {
		if !permissionsAllowsExplicitBypass(ctx, request) {
			if publictool.NoInteractiveDecisions(ctx) {
				reason := strings.TrimSpace(request.Reason)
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
			return requestApproval(ctx, eval.approveDecision, confirmRequest)
		}
		return ctx.Err()
	}

	// The host may deny a tool-required review but cannot waive it.
	if request.requireApproval && !eval.sessionApproved && hasCustomVerdict {
		if customVerdict.Decision == publictool.PermissionAllow {
			customVerdict.Decision = publictool.PermissionRequireApproval
		}
		if customVerdict.Reason != "" && customVerdict.Reason != request.Reason {
			customVerdict.Reason = request.Reason + " " + customVerdict.Reason
		}
	}

	// Stage 5: Normal authorization.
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
				approvalRequest.Reason = reason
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
					reason = fmt.Sprintf("%s requires approval", request.Tool)
				}
				return &publictool.ExecutionBlockerError{Tool: request.Tool, Reason: reason}
			}
			if DurableApprovalFromContext(ctx) {
				return &ApprovalRequiredError{Request: approvalRequest}
			}
			return requestApproval(ctx, eval.approveDecision, approvalRequest)
		default:
			return fmt.Errorf("invalid permission verdict %q for tool %q", customVerdict.Decision, request.Tool)
		}
	}

	if !eval.operationNeedsApproval && !eval.pathNeedsApproval {
		return ctx.Err()
	}
	if publictool.NoInteractiveDecisions(ctx) {
		reason := fmt.Sprintf("%s requires approval", request.Tool)
		if eval.pathNeedsApproval {
			access := "read"
			if request.PathGrant.Access == publictool.PathReadWrite {
				access = "read/write"
			}
			reason = fmt.Sprintf("%s access to %q requires approval", access, request.PathGrant.Path)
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

	if DurableApprovalFromContext(ctx) {
		return &ApprovalRequiredError{Request: approvalRequest}
	}

	return requestApproval(ctx, eval.approveDecision, approvalRequest)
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

func permissionModeFromRegistry(ctx context.Context, permissions *permissionSettings, metadata modelruntime.ToolMetadata) PermissionMode {
	if mode, ok := permissionModeFromContext(ctx); ok {
		return mode
	}
	if permissions == nil {
		return PermissionModeFullAccess
	}
	mode, _, _, _ := permissions.policy(metadata)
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

func (p *permissionSettings) policy(metadata modelruntime.ToolMetadata) (PermissionMode, PermissionApprovalDecisionHandler, publictool.PermissionPolicy, permissionDisposition) {
	if p == nil {
		return PermissionModeFullAccess, nil, nil, permissionAllowed
	}
	p.mu.RLock()
	mode, approveDecision, customPolicy := p.mode, p.approveDecision, p.customPolicy
	p.mu.RUnlock()
	return mode, approveDecision, customPolicy, permissionPolicy(mode, metadata.PermissionClass)
}

func permissionPolicy(mode PermissionMode, class modelruntime.ToolPermissionClass) permissionDisposition {
	switch profiles.Decision(string(mode), publictool.PermissionClass(class)) {
	case publictool.PermissionAllow:
		return permissionAllowed
	case publictool.PermissionRequireApproval:
		return permissionNeedsApproval
	default:
		return permissionDenied
	}
}

func requestApproval(ctx context.Context, approveDecision PermissionApprovalDecisionHandler, request PermissionRequest) error {
	if approveDecision == nil {
		return fmt.Errorf("tool %q requires approval, but no interactive approval handler is available", request.Tool)
	}
	decision := approveDecision(ctx, request)
	if err := ctx.Err(); err != nil {
		return err
	}
	if decision != ApprovalAllowOnce && decision != ApprovalAllowSession {
		return fmt.Errorf("permission denied for tool %q", request.Tool)
	}
	if decision == ApprovalAllowSession && !request.RequireExplicitConfirmation {
		if store := SessionApprovalStoreFromContext(ctx); store != nil {
			store.Add(publictool.SessionApproval{
				Tool:        request.Tool,
				Arguments:   normalizeApprovalArguments(ctx, request.Arguments, request.Fingerprint),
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

// ComputeExecutionFingerprint describes the generic execution boundary a
// session approval is bound to: workspace identity and permission mode.
// Tool-specific boundaries are appended through FingerprintTool.
func ComputeExecutionFingerprint(workspace, permissionMode string) string {
	ws := strings.TrimSpace(workspace)
	if ws == "" {
		ws = "-"
	} else {
		ws = filepath.Clean(ws)
	}
	parts := []string{
		"ws=" + ws,
		"mode=" + permissionMode,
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
		if err == nil && extra.Decision != publictool.PermissionAllow && extra.Decision != publictool.PermissionRequireApproval && extra.Decision != publictool.PermissionDeny {
			return extra, errors.New("invalid permission policy verdict")
		}
		if err != nil || extra.Decision != publictool.PermissionAllow {
			return extra, err
		}
	}
	return v, nil
}
