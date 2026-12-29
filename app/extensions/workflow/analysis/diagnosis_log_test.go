package analysis

import (
	"context"
	"strings"
	"testing"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/tool"
)

type logFixture struct{ out core.CommandOutput }

func (f logFixture) ListCommands(context.Context, string) ([]core.CommandInfo, error) {
	current := f.out.Command
	current.Status, current.ExitCode = tool.CommandRunning, nil
	return []core.CommandInfo{current}, nil
}

func (f logFixture) ReadCommand(context.Context, string, string, core.CommandReadOptions) (core.CommandOutput, error) {
	return f.out, nil
}

func TestDiagnosisPreservesCommandEvidence(t *testing.T) {
	out := core.CommandOutput{
		Command: core.CommandInfo{ID: "cmd", Command: "build", ExecutionID: "e", Status: tool.CommandFailed, ExitCode: new(7)},
		Output:  "first" + strings.Repeat("a", 4091), PreviewTail: []byte(strings.Repeat("x", 8188) + "last"),
		Error: "failed", NetworkDisabled: true, Truncated: true, NextCursor: 4096, EndCursor: 2 << 20,
		Gap: &tool.CommandRange{From: 4096, To: 4096 + (1 << 20)},
	}
	s := Service{Commands: logFixture{out}}
	logs, err := s.commandLogs(t.Context(), "s", "e")
	if err != nil || len(logs) != 1 {
		t.Fatal(err)
	}
	got := logs[0]
	if got.Status != "failed" || got.ExitCode == nil || *got.ExitCode != 7 || !got.Truncated || got.Gap == nil || *got.Gap != *out.Gap || !got.NetworkDisabled || got.Error != out.Error ||
		!strings.HasPrefix(got.Output, "first") || !strings.HasSuffix(got.Output, "last") ||
		got.Output != out.Observation(t.Context(), tool.OutputLimit{}, false).Details.Output {
		t.Fatal("diagnosis did not use the terminal snapshot")
	}
}
