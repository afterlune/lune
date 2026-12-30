// Package agentloop adapts provider requests and host tool protocols to lune.Loop.
// The root package owns execution, checkpoint transitions and cancellation.
package agentloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/afterlune/lune"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

// Agent binds model and tool handlers for a single host turn.
type Agent struct {
	requester   Requester
	tools       modelruntime.ToolExecutor
	catalog     modelruntime.ToolCatalog
	categorized modelruntime.CategorizedToolCatalog
	options     AgentOptions
}

func NewWithOptions(requester Requester, tools modelruntime.ToolExecutor, options AgentOptions) (*Agent, error) {
	if options.Execution.ModelMaxAttempts < 0 {
		return nil, errors.New("model maximum attempts must not be negative")
	}
	if requester == nil {
		return nil, errors.New("requester is required")
	}
	if tools == nil {
		return nil, errors.New("tool executor is required")
	}
	if options.Logger == nil {
		options.Logger = slog.Default()
	}
	if options.ID == "" {
		options.ID = "lead"
	}
	if options.Name == "" {
		options.Name = options.ID
	}
	if options.Profile == "" {
		options.Profile = options.Model
	}

	agent := &Agent{requester: requester, tools: tools, catalog: tools, options: options}
	if categorized, ok := tools.(modelruntime.CategorizedToolCatalog); ok {
		agent.categorized = categorized
	}

	return agent, nil
}

// StartWithTranscript starts an agent with a provider-specific request context
// and a portable conversation transcript kept separately for display and
// rebuilding context after a provider change.
func (a *Agent) StartWithTranscript(ctx context.Context, runID string, history, transcript, input *model.ResponseInput, taskOptions TaskOptions, store Checkpoints, options Options) (Result, error) {
	if taskOptions.MaxToolRounds < 0 {
		return Result{Status: StatusFailed}, errors.New("MaxToolRounds must not be negative")
	}
	state, err := initialState(history, transcript, input, taskOptions.Prefix)
	if err != nil {
		return Result{Status: StatusFailed}, err
	}
	state.SelectedCategories = append([]string(nil), taskOptions.Conversation.Categories...)
	state.SelectedTools = cloneSelectedTools(taskOptions.Conversation.SelectedTools)
	state.HostContext = taskOptions.Conversation.HostContext
	state.LastRequest = taskOptions.Conversation.LastRequest
	state.ContextAtTaskStart = true
	inputItems, _ := responseInputItems(input)
	state.ContextInsertIndex = len(state.History.Items) - len(inputItems)
	// Keep the receipt in durable conversation state until a new turn consumes it.
	// Never append an artificial user or assistant message to the transcript.
	if taskOptions.Conversation.InterruptedExecution != "" {
		message := model.InputMessage{Role: model.RoleDeveloper, Content: model.NewMessageText("Previous work was interrupted. Earlier unanswered requests are background only. Actions may already have taken effect. Do not resume cancelled work unless the user asks.")}
		state.History.Items = slices.Insert(state.History.Items, state.ContextInsertIndex, model.InputItem(message))
		state.ContextInsertIndex++
	}
	state.RunID = runID
	state.ExecutionID = taskOptions.ExecutionID
	if state.ExecutionID == "" {
		state.ExecutionID = runID
	}
	state.InvocationScope = state.ExecutionID
	state.Origins = slices.Clone(taskOptions.Origins)
	state.recordOrigin(len(state.Transcript.Items)-len(inputItems), len(inputItems), state.ExecutionID, "")
	state.AgentID = a.options.ID
	state.AgentName = a.options.Name
	state.Provider = a.options.Provider
	state.Protocol = a.options.Protocol
	state.ServerCompaction = a.options.ServerCompaction
	state.Media = a.options.Media
	state.ModelBinding = taskOptions.ModelBinding
	state.ModelContextKey = taskOptions.ModelContextKey
	state.ModelProfile = a.options.Profile
	state.Model = a.options.Model
	state.ModelOverride = strings.TrimSpace(taskOptions.Model)
	state.ReasoningEffort = taskOptions.ReasoningEffort
	state.FastMode = taskOptions.FastMode
	state.MaxToolRounds = taskOptions.MaxToolRounds
	state.TaskSettingsVersion = CurrentTaskSettingsVersion
	state.Goal = taskOptions.Goal
	state.PersonalInstructions = taskOptions.PersonalInstructions
	state.ProjectInstructionsReady = taskOptions.ProjectInstructionsReady
	state.ProjectInstructions = cloneProjectInstructions(taskOptions.ProjectInstructions)
	state.MaxOutputTokens = taskOptions.MaxOutputTokens
	state.ContextWindow = taskOptions.ContextWindow
	state.ReserveOutputTokens = taskOptions.ReserveOutputTokens
	state.AutoCompact = taskOptions.AutoCompact
	state.AutoCompactThreshold = taskOptions.AutoCompactThreshold
	state.Execution = a.options.Execution
	state.PermissionOverride = taskOptions.PermissionOverride
	state.Extensions = cloneExtensionState(taskOptions.Extensions)
	state.NoInteractiveDecisions = taskOptions.NoInteractiveDecisions
	state.ResponseText = cloneResponseText(taskOptions.ResponseText)
	if input != nil {
		state.TaskInput, err = json.Marshal(input)
		if err != nil {
			return Result{Status: StatusFailed}, fmt.Errorf("encode task input: %w", err)
		}
	}
	defer a.options.CacheWire.LogSummary(context.WithoutCancel(ctx), a.options.Logger)
	ctx, finish := WithCompactionScope(ctx)
	defer finish()
	a.options.Logger.InfoContext(ctx, "agent execution", "execution_id", state.ExecutionID, "steps", 0)
	s, err := a.session(ctx, runID, store, options)
	if err != nil {
		return Result{}, err
	}
	exec, err := s.StartState(ctx, state)
	if err != nil {
		return Result{}, err
	}
	return exec.Wait(context.Background())
}

func RekeyForkState(state State, runID, executionID string) State {
	state.RunID, state.ExecutionID = runID, executionID
	state.Private = lune.PrivateState{}
	state.PendingReceipts = maps.Clone(state.PendingReceipts)
	for i, receipt := range state.PendingReceipts {
		receipt.Private = lune.PrivateReceipt{}
		state.PendingReceipts[i] = receipt
	}
	state.PromptCacheTurnState = ""
	return state
}

func (a *Agent) Compactor() ContextCompactor {
	if a == nil {
		return nil
	}
	return a.options.Compactor
}
