package agentgraph

import (
	"context"
	"slices"
	"strings"

	"github.com/afterlune/lune/core/ext"
	"github.com/afterlune/lune/core/internal/model"
	"github.com/afterlune/lune/core/internal/modeltransport"
	publictool "github.com/afterlune/lune/core/tool"
)

// ConversationState is host-owned state saved atomically with the conversation.
// It is never inferred from user-authored message text.
type ConversationState struct {
	InterruptedExecution string              `json:"interrupted_execution,omitempty"`
	Categories           []string            `json:"categories,omitempty"`
	SelectedTools        map[string][]string `json:"selected_tools,omitempty"`
	HostContext          string              `json:"host_context,omitempty"`
	LastRequest          model.RequestTrace  `json:"last_request,omitzero"`
}

func (s State) ConversationState() ConversationState {
	out := ConversationState{
		Categories:  append([]string(nil), s.SelectedCategories...),
		HostContext: s.HostContext,
		LastRequest: s.LastRequest,
	}
	if len(s.SelectedTools) > 0 {
		out.SelectedTools = make(map[string][]string, len(s.SelectedTools))
		for category, names := range s.SelectedTools {
			out.SelectedTools[category] = append([]string(nil), names...)
		}
	}
	return out
}

const taskScope = "Follow the latest user direction. Keep earlier constraints unless superseded. Answer questions directly. Investigate side issues only when they block the requested outcome. Once verified, report remaining findings and stop. Your plans and suggestions do not authorize more work. Built-in commands run offline by default in workspace and auto. Run ordinary commands directly. For necessary internet access request sandbox_permissions=network with a short justification. If unsure try offline first. Check partial effects before retrying. Read-only permissions require offline commands. Full access already permits networking."

func (a *Agent) prepareHostContext(ctx context.Context, state State, mode string, visible []string) (State, string, error) {
	systemPrompt := taskScope
	previous := latestHostMessages(state.History.Items)
	task := taskInstructions(state.Goal, state.PlanMode)
	if !state.PlanMode && (strings.HasPrefix(state.HostContext, "Mode: Plan") || strings.HasPrefix(previous[runtimePrefix], "Mode: ")) {
		task = joinContext("Mode: Normal", task)
	}
	if state.NoInteractiveDecisions {
		task = joinContext(task, "Non-interactive. Stop and report if approval or user input is required.")
	}
	guidance := joinContext(personalInstructionContext(state.PersonalInstructions), projectInstructionContext(state.ProjectInstructions))
	text := joinContext(task, guidance)
	if len(a.options.ContextContributors) > 0 {
		identity := publictool.CallIdentityFromContext(ctx)
		for _, contributor := range a.options.ContextContributors {
			if contributor == nil {
				continue
			}
			contrib, err := contributor.ContributeContext(ctx, ext.ContextRequest{
				SessionID:      identity.SessionID,
				ExecutionID:    state.ExecutionID,
				AgentID:        state.AgentID,
				PermissionMode: mode,
				VisibleTools:   append([]string(nil), visible...),
				State:          cloneExtensionState(state.Extensions),
			})
			if err != nil {
				return state, "", err
			}
			if contrib.SystemPromptSection != "" {
				systemPrompt = joinContext(systemPrompt, contrib.SystemPromptSection)
			}
			if contrib.RuntimeSection != "" {
				task = joinContext(task, contrib.RuntimeSection)
			}
			if contrib.GuidanceSection != "" {
				guidance = joinContext(guidance, contrib.GuidanceSection)
			}
			if len(contrib.StateUpdates) > 0 {
				state.Extensions = mergeExtensionState(state.Extensions, contrib.StateUpdates)
			}
		}
		text = joinContext(task, guidance)
	}
	if a.options.ContextBuilder != nil {
		identity := publictool.CallIdentityFromContext(ctx)
		out, err := a.options.ContextBuilder.BuildContext(ctx, RuntimeContextInput{
			SessionID:              identity.SessionID,
			ExecutionID:            state.ExecutionID,
			AgentID:                state.AgentID,
			TeamBranch:             state.TeamBranch,
			TeamDepth:              state.TeamDepth,
			MaxTeamChildren:        state.Execution.MaxTeamChildrenPerAgent,
			MaxTeamDepth:           state.Execution.MaxTeamDepth,
			PermissionMode:         mode,
			PlanMode:               state.PlanMode,
			TeamEnabled:            a.options.Team != nil,
			NoInteractiveDecisions: state.NoInteractiveDecisions,
			Goal:                   state.Goal,
			PersonalInstructions:   state.PersonalInstructions,
			ProjectInstructions:    cloneProjectInstructions(state.ProjectInstructions),
			VisibleTools:           append([]string(nil), visible...),
			DefaultSystemPrompt:    systemPrompt,
			DefaultRuntimeContext:  text,
		})
		if err != nil {
			return state, "", err
		}
		if out.SystemPrompt != "" {
			systemPrompt = out.SystemPrompt
		}
		if out.RuntimeContext != "" {
			text = out.RuntimeContext
			task, guidance = text, ""
		}
	}
	var additions []model.InputItem
	for _, section := range []struct{ prefix, content string }{
		{runtimePrefix, task}, {guidancePrefix, guidance},
	} {
		old := previous[section.prefix]
		next := section.content
		if next == "" {
			if old == "" {
				continue
			}
			next = "Cleared."
		}
		if old != next {
			additions = append(additions, model.InputMessage{Role: model.RoleDeveloper, Content: model.NewMessageText(section.prefix + next)})
		}
	}
	if len(additions) > 0 {
		index := len(state.History.Items)
		if state.ContextAtTaskStart && state.ContextInsertIndex >= 0 && state.ContextInsertIndex <= index {
			index = state.ContextInsertIndex
		}
		state.History.Items = slices.Insert(state.History.Items, index, additions...)
	}
	state.HostContext = text
	state.ContextAtTaskStart = false
	return state, systemPrompt, nil
}

const (
	runtimePrefix  = modeltransport.RuntimePrefix
	guidancePrefix = modeltransport.GuidancePrefix
)

func joinContext(first, second string) string {
	if first == "" {
		return second
	}
	if second == "" {
		return first
	}
	return first + "\n\n" + second
}

// Only developer messages can be host snapshots. User text, including a
// quoted snapshot or command reminder, always remains a user turn.
func latestHostMessages(items []model.InputItem) map[string]string {
	latest := make(map[string]string, 2)
	for i := len(items) - 1; i >= 0 && len(latest) < 2; i-- {
		msg, ok := items[i].(model.InputMessage)
		if !ok || msg.Role != model.RoleDeveloper || msg.Content.Text == nil {
			continue
		}
		for _, prefix := range []string{runtimePrefix, guidancePrefix} {
			if content, ok := strings.CutPrefix(*msg.Content.Text, prefix); ok && latest[prefix] == "" {
				latest[prefix] = content
			}
		}
	}
	return latest
}

// Keep the latest snapshot of each section that would otherwise be lost
// when the older part of a conversation is replaced by a summary.
func missingHostMessages(head, tail []model.InputItem) []model.InputItem {
	old, kept := latestHostMessages(head), latestHostMessages(tail)
	var missing []model.InputItem
	for _, prefix := range []string{runtimePrefix, guidancePrefix} {
		if old[prefix] != "" && kept[prefix] == "" {
			missing = append(missing, model.InputMessage{Role: model.RoleDeveloper, Content: model.NewMessageText(prefix + old[prefix])})
		}
	}
	return missing
}

func IsHostContextMessage(message model.InputMessage) bool {
	return modeltransport.InlineRole(message) != message.Role
}
