// Package prompt contributes Lune's byte-stable coding system prompt as an
// ext.ContextContributor.
package prompt

import (
	"context"

	"github.com/afterlune/lune/app/internal/host/ext"
)

// TaskScope is byte-identical to the original kernel taskScope system prompt.
const TaskScope = "Follow the latest user direction. Keep earlier constraints unless superseded. Answer questions directly. Investigate side issues only when they block the requested outcome. Once verified, report remaining findings and stop. Your plans and suggestions do not authorize more work. Built-in commands run offline by default in workspace and auto. Run ordinary commands directly. For necessary internet access request sandbox_permissions=network with a short justification. If unsure try offline first. Check partial effects before retrying. Read-only permissions require offline commands. Full access already permits networking."

// Contributor supplies the coding system prompt through ext.ContextContributor.
type Contributor struct{}

// Name identifies this context contributor.
func (Contributor) Name() string { return "lune.coding.prompt" }

// ContributeContext returns the byte-stable coding system prompt section.
func (Contributor) ContributeContext(_ context.Context, _ ext.ContextRequest) (ext.ContextContribution, error) {
	return ext.ContextContribution{
		SystemPromptSection: TaskScope,
	}, nil
}
