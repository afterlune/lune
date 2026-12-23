package prompt

import (
	"context"
	"testing"

	"github.com/afterlune/lune/app/internal/host/ext"
)

func TestTaskScopeByteStable(t *testing.T) {
	const want = "Follow the latest user direction. Keep earlier constraints unless superseded. Answer questions directly. Investigate side issues only when they block the requested outcome. Once verified, report remaining findings and stop. Your plans and suggestions do not authorize more work. Built-in commands run offline by default in workspace and auto. Run ordinary commands directly. For necessary internet access request sandbox_permissions=network with a short justification. If unsure try offline first. Check partial effects before retrying. Read-only permissions require offline commands. Full access already permits networking."
	if TaskScope != want {
		t.Fatalf("TaskScope drifted:\n got: %q\nwant: %q", TaskScope, want)
	}
	contrib, err := (Contributor{}).ContributeContext(context.Background(), ext.ContextRequest{})
	if err != nil {
		t.Fatalf("ContributeContext: %v", err)
	}
	if contrib.SystemPromptSection != want {
		t.Fatalf("SystemPromptSection = %q, want %q", contrib.SystemPromptSection, want)
	}
	if contrib.RuntimeSection != "" || contrib.GuidanceSection != "" {
		t.Fatalf("unexpected non-system sections: %#v", contrib)
	}
}
