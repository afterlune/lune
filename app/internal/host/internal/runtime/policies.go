package runtime

import "github.com/afterlune/lune/app/internal/host/internal/agentloop"

type ContextCompactionRequest = agentloop.ContextCompactionRequest
type ContextCompactor = agentloop.ContextCompactor
type ContextCompactionTrigger = agentloop.ContextCompactionTrigger

type ProjectInstruction = agentloop.ProjectInstruction
type InstructionLoadRequest = agentloop.InstructionLoadRequest
type InstructionProvider = agentloop.InstructionProvider

type RuntimeContextInput = agentloop.RuntimeContextInput
type RuntimeContextOutput = agentloop.RuntimeContextOutput
type RuntimeContextBuilder = agentloop.RuntimeContextBuilder

type ModelRetryAction = agentloop.ModelRetryAction

const (
	ModelRetryFail  = agentloop.ModelRetryFail
	ModelRetryWait  = agentloop.ModelRetryWait
	ModelRetryPause = agentloop.ModelRetryPause
)

type ModelRetryInput = agentloop.ModelRetryInput
type ModelRetryDecision = agentloop.ModelRetryDecision
type ModelRetryPolicy = agentloop.ModelRetryPolicy
