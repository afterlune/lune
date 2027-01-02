package tui

import (
	"encoding/json"
	"os"
	"testing"

	core "github.com/afterlune/lune/app/internal/host"
)

func TestRuntimeStateContract(t *testing.T) {
	data, err := os.ReadFile("../../../scripts/testdata/runtime-state.json")
	var cases []struct {
		core.RuntimeState
		Name                string
		Processing, Pending bool
	}
	if err != nil || json.Unmarshal(data, &cases) != nil || len(cases) == 0 {
		t.Fatal("runtime cases", err)
	}
	for _, tc := range cases {
		var r runState
		r.restoreFrom(tc.Task)
		if r.processing != tc.Processing || tc.Task.Status.Processing() != tc.Processing || tc.Task.Status.HasPendingWork(len(tc.Queue)) != tc.Pending {
			t.Error(tc.Name)
		}
		if (tc.Processing || tc.Task.Status == core.TaskPaused) != (r.runningExecution != "") {
			t.Error("wrong execution after restore", tc.Name)
		}
	}
}
