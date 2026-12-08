package runtime

import "github.com/afterlune/lune/core/internal/agentgraph"

type ContextCompactionRequest = agentgraph.ContextCompactionRequest
type ContextCompactor = agentgraph.ContextCompactor
type ContextCompactionTrigger = agentgraph.ContextCompactionTrigger

type ProjectInstruction = agentgraph.ProjectInstruction
type InstructionLoadRequest = agentgraph.InstructionLoadRequest
type InstructionProvider = agentgraph.InstructionProvider

type RuntimeContextInput = agentgraph.RuntimeContextInput
type RuntimeContextOutput = agentgraph.RuntimeContextOutput
type RuntimeContextBuilder = agentgraph.RuntimeContextBuilder

type ModelRetryAction = agentgraph.ModelRetryAction

const (
	ModelRetryFail  = agentgraph.ModelRetryFail
	ModelRetryWait  = agentgraph.ModelRetryWait
	ModelRetryPause = agentgraph.ModelRetryPause
)

type ModelRetryInput = agentgraph.ModelRetryInput
type ModelRetryDecision = agentgraph.ModelRetryDecision
type ModelRetryPolicy = agentgraph.ModelRetryPolicy
