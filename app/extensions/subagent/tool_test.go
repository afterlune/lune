package subagent

import (
	"encoding/json"
	"testing"
)

func TestSubagentContract(t *testing.T) {
	d := delegate{}
	def := d.Definition()
	if def.Name != "subagent" || def.Description != "Delegate one self-contained task and return its answer. Issue independent read tasks together for parallel execution. By default the child is read-only with fresh context. Fork copies committed conversation history. Write access requires parent workspace permission. Children cannot ask for approval." {
		t.Fatalf("unexpected definition %+v", def)
	}
	var schema struct {
		Required             []string
		Properties           map[string]json.RawMessage
		AdditionalProperties bool
	}
	if err := json.Unmarshal(def.Parameters, &schema); err != nil || len(schema.Required) != 1 || schema.Required[0] != "task" || len(schema.Properties) != 4 || schema.AdditionalProperties {
		t.Fatalf("invalid parameters %s", def.Parameters)
	}
	for _, tc := range []struct {
		input           string
		valid, parallel bool
	}{
		{`{"task":"inspect"}`, true, true},
		{`{"task":"inspect","mode":"fork","model":"worker","access":"read"}`, true, true},
		{`{"task":"edit","access":"write"}`, true, false},
		{`{"task":" "}`, false, false},
		{`{"task":"edit","access":"admin"}`, false, false},
		{`{"task":"inspect","mode":"async"}`, false, false},
		{`{"task":"inspect","extra":true}`, false, false},
	} {
		_, err := parse([]byte(tc.input))
		if (err == nil) != tc.valid || d.IsConcurrencySafe(t.Context(), []byte(tc.input)) != tc.parallel {
			t.Errorf("wrong classification for %s, error %v", tc.input, err)
		}
	}
}

func TestSubagentReturnsOnlyAssistantText(t *testing.T) {
	raw := json.RawMessage(`{"output":[{"type":"reasoning","summary":[{"type":"summary_text","text":"internal"}]},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"visible"}]}]}`)
	if got, err := extractAssistantText(raw); err != nil || got != "visible" {
		t.Fatalf("%q %v", got, err)
	}
}
