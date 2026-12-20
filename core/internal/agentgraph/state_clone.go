package agentgraph

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"github.com/afterlune/lune/core/internal/model"
	publictool "github.com/afterlune/lune/core/tool"
)

func cloneState(state State) (State, error) {
	if math.IsNaN(state.AutoCompactThreshold) || math.IsInf(state.AutoCompactThreshold, 0) {
		return State{}, errors.New("clone state: auto compact threshold must be finite")
	}
	clone := state
	if state.ModelFailure != nil {
		failure := *state.ModelFailure
		clone.ModelFailure = &failure
	}
	clone.PlanAuthorization = clonePlanAuthorization(state.PlanAuthorization)
	clone.ResponseText = cloneResponseText(state.ResponseText)
	clone.ProjectInstructions = append([]ProjectInstruction(nil), state.ProjectInstructions...)
	var err error
	if clone.History, err = model.CloneResponseInput(state.History); err != nil {
		return State{}, fmt.Errorf("clone history: %w", err)
	}
	if clone.Transcript, err = model.CloneResponseInput(state.Transcript); err != nil {
		return State{}, fmt.Errorf("clone transcript: %w", err)
	}
	clone.LastRequest.Changes = append([]string(nil), state.LastRequest.Changes...)
	clone.SelectedCategories = append([]string(nil), state.SelectedCategories...)
	if state.SelectedTools != nil {
		clone.SelectedTools = make(map[string][]string, len(state.SelectedTools))
		for category, names := range state.SelectedTools {
			clone.SelectedTools[category] = append([]string(nil), names...)
		}
	}
	clone.PendingCalls = append([]model.OutputFunctionCall(nil), state.PendingCalls...)
	if state.PendingBatchOutputs != nil {
		clone.PendingBatchOutputs = make(map[int]model.InputFunctionCallOutput, len(state.PendingBatchOutputs))
		for idx, out := range state.PendingBatchOutputs {
			clonedOut := out
			clonedOut.Output, err = model.CloneToolOutput(out.Output)
			if err != nil {
				return State{}, fmt.Errorf("clone pending batch output %d: %w", idx, err)
			}
			if len(out.TranscriptOnly) > 0 {
				clonedTranscript, transcriptErr := model.CloneToolOutput(model.NewToolOutputParts(out.TranscriptOnly...))
				if transcriptErr != nil {
					return State{}, fmt.Errorf("clone pending batch transcript %d: %w", idx, transcriptErr)
				}
				clonedOut.TranscriptOnly = clonedTranscript.Parts
			} else if out.TranscriptOnly != nil {
				clonedOut.TranscriptOnly = []model.ContentPart{}
			}
			clone.PendingBatchOutputs[idx] = clonedOut
		}
	}
	clone.VisibleTools = append([]string(nil), state.VisibleTools...)
	clone.AllowedTools = append([]string(nil), state.AllowedTools...)
	clone.PendingSteeringInputs = make([]SteeringInput, len(state.PendingSteeringInputs))
	for index, input := range state.PendingSteeringInputs {
		clone.PendingSteeringInputs[index] = input
		clone.PendingSteeringInputs[index].Input, err = model.CloneResponseInput(input.Input)
		if err != nil {
			return State{}, fmt.Errorf("clone pending steering input: %w", err)
		}
	}
	if clone.FinalResponse, err = model.CloneModelResponse(state.FinalResponse); err != nil {
		return State{}, fmt.Errorf("clone final response: %w", err)
	}
	clone.TeamAssignments = append([]TeamAssignment(nil), state.TeamAssignments...)
	clone.TeamBranchModes = append([]string(nil), state.TeamBranchModes...)
	if state.TeamForkBaseInput != nil && (state.TeamForkBaseInput.Text != nil || state.TeamForkBaseInput.Items != nil) {
		forkInput, err := model.CloneResponseInput(*state.TeamForkBaseInput)
		if err != nil {
			return State{}, fmt.Errorf("clone team fork input: %w", err)
		}
		clone.TeamForkBaseInput = &forkInput
	} else {
		clone.TeamForkBaseInput = nil
	}
	if state.UserQuestions != nil {
		clone.UserQuestions = make([]model.UserQuestionItem, len(state.UserQuestions))
		for index, question := range state.UserQuestions {
			clone.UserQuestions[index] = question
			clone.UserQuestions[index].Options = append([]model.UserQuestionOption(nil), question.Options...)
		}
	}
	clone.UserAnswers = append([]model.UserQuestionResponse(nil), state.UserAnswers...)
	if state.PendingSubagentDispatch != nil {
		dispatch := *state.PendingSubagentDispatch
		dispatch.Assignments = append([]TeamAssignment(nil), state.PendingSubagentDispatch.Assignments...)
		dispatch.BranchModes = append([]string(nil), state.PendingSubagentDispatch.BranchModes...)
		clone.PendingSubagentDispatch = &dispatch
	}
	clone.SubagentDispatchResults = append([]TeamMemberResult(nil), state.SubagentDispatchResults...)
	if state.PendingExternalWait != nil {
		if len(state.PendingExternalWait.Metadata) > 0 && !json.Valid(state.PendingExternalWait.Metadata) {
			return State{}, errors.New("clone state: pending external wait metadata is invalid JSON")
		}
		waitCopy := *state.PendingExternalWait
		if state.PendingExternalWait.ResumeAt != nil {
			resumeAt := state.PendingExternalWait.ResumeAt.UTC()
			waitCopy.ResumeAt = &resumeAt
		}
		if len(state.PendingExternalWait.Metadata) > 0 {
			waitCopy.Metadata = append(json.RawMessage(nil), state.PendingExternalWait.Metadata...)
		} else if state.PendingExternalWait.Metadata != nil {
			waitCopy.Metadata = json.RawMessage{}
		}
		clone.PendingExternalWait = &waitCopy
	}
	if clone.ExternalWaitResult, err = cloneExternalWaitResponse(state.ExternalWaitResult); err != nil {
		return State{}, fmt.Errorf("clone external wait result: %w", err)
	}
	if state.PendingApproval != nil {
		approval := *state.PendingApproval
		approval.Arguments = append(json.RawMessage(nil), state.PendingApproval.Arguments...)
		if state.PendingApproval.PathGrant != nil {
			grant := *state.PendingApproval.PathGrant
			approval.PathGrant = &grant
		}
		clone.PendingApproval = &approval
	}
	if len(state.TaskInput) > 0 {
		if !json.Valid(state.TaskInput) {
			return State{}, errors.New("clone state: task input is invalid JSON")
		}
		clone.TaskInput = append(json.RawMessage(nil), state.TaskInput...)
	} else {
		clone.TaskInput = nil
	}
	if state.Extensions != nil {
		clone.Extensions = make(map[string]json.RawMessage, len(state.Extensions))
		for k, v := range state.Extensions {
			if len(v) > 0 {
				if !json.Valid(v) {
					return State{}, fmt.Errorf("clone state: extension %q state is invalid JSON", k)
				}
				clone.Extensions[k] = append(json.RawMessage(nil), v...)
			} else if v != nil {
				clone.Extensions[k] = json.RawMessage{}
			}
		}
	}
	return clone, nil
}

func cloneExtensionState(src map[string]json.RawMessage) map[string]json.RawMessage {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]json.RawMessage, len(src))
	for k, v := range src {
		if len(v) > 0 {
			out[k] = append(json.RawMessage(nil), v...)
		} else if v != nil {
			out[k] = json.RawMessage{}
		}
	}
	return out
}

func mergeExtensionState(dst, updates map[string]json.RawMessage) map[string]json.RawMessage {
	if len(updates) == 0 {
		return dst
	}
	if dst == nil {
		dst = make(map[string]json.RawMessage, len(updates))
	}
	for k, v := range updates {
		if len(v) == 0 {
			delete(dst, k)
			continue
		}
		dst[k] = append(json.RawMessage(nil), v...)
	}
	return dst
}

func clonePlanAuthorization(authorization publictool.PlanAuthorization) publictool.PlanAuthorization {
	authorization.Paths = append([]publictool.PathGrant(nil), authorization.Paths...)
	authorization.AllowedTools = append([]string(nil), authorization.AllowedTools...)
	authorization.ApprovedHighRiskCommands = append([]string(nil), authorization.ApprovedHighRiskCommands...)
	return authorization
}

func cloneResponseText(src *model.ResponseText) *model.ResponseText {
	if src == nil {
		return nil
	}
	copyValue := *src
	if len(src.Format.Schema) > 0 {
		copyValue.Format.Schema = append(json.RawMessage(nil), src.Format.Schema...)
	} else if src.Format.Schema != nil {
		copyValue.Format.Schema = json.RawMessage{}
	}
	if src.Format.Strict != nil {
		strict := *src.Format.Strict
		copyValue.Format.Strict = &strict
	}
	return &copyValue
}

func cloneExternalWaitResponse(src *ExternalWaitResponse) (*ExternalWaitResponse, error) {
	if src == nil {
		return nil, nil
	}
	copyValue := *src
	if src.ModelOutput != nil {
		outCopy, err := model.CloneToolOutput(*src.ModelOutput)
		if err != nil {
			return nil, fmt.Errorf("clone external wait output: %w", err)
		}
		copyValue.ModelOutput = &outCopy
	}
	return &copyValue, nil
}
