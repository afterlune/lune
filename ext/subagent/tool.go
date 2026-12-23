package subagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/afterlune/lune/core"
	"github.com/afterlune/lune/core/model"
	"github.com/afterlune/lune/core/storage"
	"github.com/afterlune/lune/core/tool"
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
	return tool.Definition{Name: ToolName, Description: "Delegate one self-contained task and return its answer. Issue independent read tasks together for parallel execution. By default the child is read-only with fresh context. Fork copies committed conversation history. Write access requires parent workspace permission. Children cannot ask for approval.",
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

// The queue can restart a turn without its caller's context. Store depth on the
// child and charge each invocation once across all rounds of the parent turn.
func (t delegate) reserve(ctx context.Context, id tool.CallIdentity) (int, error) {
	docs := t.c.DocumentStore()
	if docs == nil || id.SessionID == "" || id.ExecutionID == "" || id.InvocationID == "" {
		return 0, errors.New("subagent requires a durable parent invocation")
	}
	depth := 0
	doc, ok, err := docs.GetDocument(ctx, id.SessionID, ToolName, "depth")
	if err != nil {
		return 0, err
	}
	if ok && (json.Unmarshal(doc.Data, &depth) != nil || depth < 1) {
		return 0, errors.New("invalid subagent depth")
	}
	if depth >= t.cfg.EffectiveDepth() {
		return 0, fmt.Errorf("subagent depth limit %d reached", depth)
	}
	_, changed, err := docs.MutateDocument(ctx, id.SessionID, ToolName, "children:"+id.ExecutionID, id.InvocationID, func(current *storage.Document) (*storage.Document, error) {
		if current != nil && current.Version >= int64(t.cfg.EffectiveChildren()) {
			return nil, errors.New("subagent child limit reached")
		}
		return &storage.Document{Data: json.RawMessage("true")}, nil
	}, nil)
	if err != nil {
		return 0, err
	}
	if !changed {
		return 0, errors.New("subagent invocation already reserved")
	}
	return depth + 1, nil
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
	parent, err := t.c.GetSession(ctx, id.SessionID)
	if err != nil {
		return "", err
	}
	// Only model preferences and context limits may cross the session boundary.
	settings := core.SessionSettings{ModelProfile: id.ModelProfile, PermissionMode: mode,
		ContextWindow: parent.Settings.ContextWindow, ReserveOutputTokens: parent.Settings.ReserveOutputTokens,
		AutoCompact: parent.Settings.AutoCompact, AutoCompactThreshold: parent.Settings.AutoCompactThreshold}
	profiles := make(map[string]core.ModelOption)
	for _, profile := range t.c.ListModelProfiles() {
		profiles[profile.Profile] = profile
	}
	role, enabled, err := ResolveSubagentRole(parent.Settings, t.c.ProjectContextDefaults(), profiles)
	if err != nil {
		return "", err
	}
	if enabled {
		settings.ModelProfile = role.Profile
		settings.ReasoningEffort = role.Effort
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
		settings.ModelProfile = a.Model
	}
	if _, ok := profiles[settings.ModelProfile]; !ok {
		return "", fmt.Errorf("unknown subagent profile %q", settings.ModelProfile)
	}
	var history json.RawMessage
	if a.Mode == "fork" {
		history = parent.History
	}
	input, err := core.NewTaskInput(a.Task)
	if err != nil {
		return "", err
	}
	depth, err := t.reserve(ctx, id)
	if err != nil {
		return "", err
	}
	child, err := t.c.CreateSessionWithSettings(ctx, history, settings)
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, t.c.DeleteSession(context.WithoutCancel(ctx), child.ID)) }()
	_, _, err = t.c.DocumentStore().MutateDocument(ctx, child.ID, ToolName, "depth", "", func(*storage.Document) (*storage.Document, error) {
		data, err := json.Marshal(depth)
		return &storage.Document{Data: data}, err
	}, nil)
	if err != nil {
		return "", err
	}
	res, err := t.c.RunTask(ctx, core.TaskRequest{SessionID: child.ID, Input: input, PermissionLimit: limit, NoInteractiveDecisions: true})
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
