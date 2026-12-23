package runtime

import (
	"encoding/json"
	"testing"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
)

func TestPersonalInstructionsRestoreFromCheckpointSnapshot(t *testing.T) {
	encoded, err := json.Marshal(agentloop.State{PersonalInstructions: "original user preferences"})
	if err != nil {
		t.Fatal(err)
	}
	var resumed agentloop.State
	if err := json.Unmarshal(encoded, &resumed); err != nil {
		t.Fatal(err)
	}
	if options := taskOptionsFromState(resumed); options.PersonalInstructions != "original user preferences" {
		t.Fatalf("restored personal instructions = %q", options.PersonalInstructions)
	}

	var legacy agentloop.State
	if err := json.Unmarshal([]byte(`{"task_settings_version":7}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if options := taskOptionsFromState(legacy); options.PersonalInstructions != "" {
		t.Fatalf("legacy checkpoint personal instructions = %q, want empty", options.PersonalInstructions)
	}
}
