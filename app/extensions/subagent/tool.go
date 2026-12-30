package subagent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/tool"
)

const ToolName = "subagent"

type delegate struct {
	c   *core.Core
	cfg Config
}

// Registration creates the synchronous one-task delegate for this runtime.
func Registration(c *core.Core, cfg Config) tool.Registration {
	return tool.Registration{Tool: delegate{c, cfg}, Metadata: tool.Metadata{
		Category:        tool.Category{Name: ToolName, Description: "Delegate a task to a child agent."},
		PermissionClass: tool.PermissionSessionControl,
		AlwaysVisible:   true,
		// A child may run tools. Even a parallel-safe read delegation must never
		// be automatically replayed after a crash.
		ReadOnly:  false,
		Delegates: true,
	}}
}

func (delegate) Definition() tool.Definition {
	return tool.Definition{Name: ToolName, Description: "Delegate one self-contained task and return its answer. By default the child is read-only with fresh context. Fork copies committed conversation history. Write access requires parent workspace permission. Children cannot ask for approval.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"task":{"type":"string","minLength":1},"model":{"type":"string","description":"Optional model profile"},"mode":{"type":"string","enum":["task","fork"]},"access":{"type":"string","enum":["read","write"]}},"required":["task"],"additionalProperties":false}`)}
}

type assignment struct {
	Task   string `json:"task"`
	Model  string `json:"model"`
	Mode   string `json:"mode"`
	Access string `json:"access"`
}

func parse(raw json.RawMessage) (assignment, error) {
	var a assignment
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if !json.Valid(raw) || d.Decode(&a) != nil || strings.TrimSpace(a.Task) == "" {
		return a, errors.New("expected a single subagent task")
	}
	if a.Mode == "" {
		a.Mode = "task"
	}
	if a.Access == "" {
		a.Access = "read"
	}
	if a.Mode != "task" && a.Mode != "fork" || a.Access != "read" && a.Access != "write" {
		return a, errors.New("invalid subagent mode or access")
	}
	return a, nil
}

func (delegate) IsConcurrencySafe(_ context.Context, raw json.RawMessage) bool {
	a, err := parse(raw)
	return err == nil && a.Access == "read"
}

func (t delegate) Run(ctx context.Context, raw json.RawMessage) tool.Result {
	a, err := parse(raw)
	if err != nil {
		return tool.Result{Err: err}
	}
	output, err := t.run(ctx, a)
	return tool.Result{Output: output, Err: err}
}

func (t delegate) run(ctx context.Context, a assignment) (output string, err error) {
	id := tool.CallIdentityFromContext(ctx)
	limit := core.PermissionReadOnly
	if a.Access == "write" {
		limit = core.PermissionWorkspace
	}
	mode, err := t.c.PermissionProvider().Restrict(id.PermissionMode, string(limit))
	if err != nil {
		return "", err
	}
	if mode != string(limit) {
		return "", errors.New("parent permission does not allow requested subagent access")
	}
	parent, settings, err := t.destination(ctx, a, mode)
	if err != nil {
		return "", err
	}
	prep, err := t.authorize(ctx, a, settings.ModelProfile)
	if err != nil {
		return "", err
	}
	if ctx.Value(delegationApproval{}) != prep.ExtraFingerprint {
		return "", errors.New("missing or stale delegation authorization")
	}
	var history json.RawMessage
	if a.Mode == "fork" {
		history, err = parent.PortableTranscript()
		if err != nil {
			return "", err
		}
	}
	input, err := core.NewTaskInput(a.Task)
	if err != nil {
		return "", err
	}
	res, err := t.c.RunChildTask(ctx, history, settings, input, t.cfg.EffectiveChildren(), t.cfg.EffectiveDepth())
	if err != nil {
		return "", err
	}
	if res.Status != core.TaskCompleted {
		return "", fmt.Errorf("subagent stopped with status %s", res.Status)
	}
	text, err := extractAssistantText(res.Response)
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(map[string]string{"id": id.InvocationID, "model": settings.ModelProfile, "mode": a.Mode, "text": text})
	return string(data), err
}

func extractAssistantText(raw json.RawMessage) (string, error) {
	var response model.ModelResponse
	if err := json.Unmarshal(raw, &response); err != nil {
		return "", err
	}
	var parts []string
	for _, item := range response.Output {
		msg, ok := item.(model.OutputMessage)
		if !ok || msg.Role != model.RoleAssistant {
			continue
		}
		for _, part := range msg.Content {
			if text, ok := part.(model.OutputText); ok && text.Text != "" {
				parts = append(parts, text.Text)
			}
		}
	}
	if len(parts) == 0 {
		return "", errors.New("subagent returned no assistant text")
	}
	return strings.Join(parts, "\n"), nil
}

type delegationApproval struct{}

func (t delegate) destination(ctx context.Context, a assignment, mode string) (core.Session, core.SessionSettings, error) {
	id := tool.CallIdentityFromContext(ctx)
	parent, err := t.c.GetSession(ctx, id.SessionID)
	if err != nil {
		return core.Session{}, core.SessionSettings{}, err
	}
	// Only model preferences and context limits may cross the session boundary.
	settings := core.SessionSettings{ModelProfile: id.ModelProfile, PermissionMode: mode,
		MaxOutputTokens: parent.Settings.MaxOutputTokens, ContextWindow: parent.Settings.ContextWindow, ReserveOutputTokens: parent.Settings.ReserveOutputTokens,
		AutoCompact: parent.Settings.AutoCompact, AutoCompactThreshold: parent.Settings.AutoCompactThreshold}
	profiles := make(map[string]core.ModelOption)
	for _, profile := range t.c.ListModelProfiles() {
		profiles[profile.Profile] = profile
	}
	role, enabled, err := ResolveSubagentRole(parent.Settings, t.c.ProjectContextDefaults(), profiles)
	if err != nil {
		return core.Session{}, core.SessionSettings{}, err
	}
	if enabled {
		settings.ModelProfile = role.Profile
		settings.ReasoningEffort = role.Effort
		settings.ContextWindow = nil
		settings.MaxOutputTokens = nil
		if role.MaxOutputTokens > 0 {
			settings.MaxOutputTokens = &role.MaxOutputTokens
		}
		if role.ContextWindow > 0 {
			settings.ContextWindow = &role.ContextWindow
		}
		settings.ReserveOutputTokens = &role.ReserveOutputTokens
		settings.AutoCompact = &role.AutoCompact
		if role.AutoCompactThreshold > 0 {
			settings.AutoCompactThreshold = &role.AutoCompactThreshold
		}
	}
	if a.Model != "" {
		if a.Model != settings.ModelProfile {
			settings.ContextWindow = nil
			settings.MaxOutputTokens = nil
		}
		settings.ModelProfile = a.Model
	}
	if _, ok := profiles[settings.ModelProfile]; !ok {
		return core.Session{}, core.SessionSettings{}, fmt.Errorf("unknown subagent profile %q", settings.ModelProfile)
	}

	return parent, settings, nil
}

func (t delegate) authorize(ctx context.Context, a assignment, target string) (tool.AuthorizationPrep, error) {
	var prep tool.AuthorizationPrep
	source := tool.CallIdentityFromContext(ctx).ModelProfile
	from, src, err := t.c.ModelServiceIdentity(source)
	if err != nil {
		return prep, err
	}
	to, dst, err := t.c.ModelServiceIdentity(target)
	if err != nil {
		return prep, err
	}
	data, _ := json.Marshal([]string{source, src, target, dst, a.Mode, a.Access})
	prep.ExtraFingerprint = fmt.Sprintf(":delegation:%x", sha256.Sum256(data))
	if src != dst {
		payload := "the delegated task"
		if a.Mode == "fork" {
			payload = "the delegated task and committed conversation history"
		}
		prep.RequireExplicitConfirmation = true
		prep.Reason = fmt.Sprintf("Share %s from provider %q with provider %q (profile %q, %s access)?", payload, from, to, target, a.Access)
	}
	return prep, nil
}

func (t delegate) PrepareAuthorization(ctx context.Context, raw json.RawMessage, mode string, _ bool) (tool.AuthorizationPrep, error) {
	a, err := parse(raw)
	if err != nil {
		return tool.AuthorizationPrep{}, err
	}
	_, settings, err := t.destination(ctx, a, mode)
	if err != nil {
		return tool.AuthorizationPrep{}, err
	}
	return t.authorize(ctx, a, settings.ModelProfile)
}

func (delegate) FinalizeAuthorization(ctx context.Context, _ json.RawMessage, prep tool.AuthorizationPrep) (context.Context, error) {
	return context.WithValue(ctx, delegationApproval{}, prep.ExtraFingerprint), nil
}

// Install atomically replaces the delegation tool or withdraws it when disabled.
func Install(c *core.Core, cfg Config) error {
	var registrations []tool.Registration
	if cfg.MaxChildrenPerAgent > 0 {
		registrations = []tool.Registration{Registration(c, cfg)}
	}
	return c.ReplaceToolGroup("lune.subagent", registrations)
}
