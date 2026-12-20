package agentgraph

import (
	"strings"
	"testing"
)

func TestRuntimeToolDescriptionsRetainDecisionAndDispatchConstraints(t *testing.T) {
	team := benchmarkTeamExecutor{}
	definitions := map[string]string{
		"delegate_team": teamDispatchDefinition(team).Description,
	}
	want := map[string][]string{
		"delegate_team": {
			"independent tasks", "distinct deliverables", "task gives each member only its assignment",
			"same provider/model", "may reuse cache", "other profiles receive only their assignment", "inspect the workspace", "share workspace and permissions",
			"minimum_successes null uses host default", "zero waits for all",
		},
	}
	for name, terms := range want {
		description := strings.ToLower(definitions[name])
		for _, term := range terms {
			if !strings.Contains(description, strings.ToLower(term)) {
				t.Errorf("%s description %q is missing %q", name, description, term)
			}
		}
	}
}
