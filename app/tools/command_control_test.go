package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/app/extensions/commands"
	"github.com/afterlune/lune/app/internal/host/storage/memory"
	"github.com/afterlune/lune/app/internal/host/tool"
)

func TestCommandStatusFindAndDiscovery(t *testing.T) {
	db := memory.NewSessionStore()
	defer db.Close()
	ctx := tool.WithCallIdentity(t.Context(), tool.CallIdentity{SessionID: "session", ExecutionID: "task", AgentID: "lead", PermissionMode: "workspace"})
	allow := true
	ctx = tool.WithInvocationHistory(ctx, tool.InvocationHistory{Binding: "private-scope", Retained: func(_ context.Context, refs []tool.InvocationRef) ([]bool, error) {
		res := make([]bool, len(refs))
		for i := range refs {
			res[i] = allow
		}
		return res, nil
	}})
	exec := commandExecutorFunc(func(context.Context, tool.CommandRequest) (tool.CommandResult, error) {
		return tool.CommandResult{Output: "hidden\nstart\nfind it here\nprivate\n", ExitCode: new(0)}, nil
	})
	m, err := commands.New(ctx, commands.NewDocumentStore(db), exec, tool.CommandOptions{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close(context.Background())
	if err = m.OpenScope("task", ctx); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for i := range 10 {
		inv := fmt.Sprintf("inv-%02d", i)
		r, err := m.Start(tool.WithInvocationID(ctx, inv), tool.CommandRequest{Command: fmt.Sprintf("cmd-%d %s\nbody", i, strings.Repeat("中", 80)), InvocationID: inv}, 0, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, r.Command.ID)
	}
	status := CommandControlTool{Manager: m}
	var refs struct {
		Commands []struct {
			ID      string `json:"command_id"`
			Command string `json:"command"`
		} `json:"commands"`
		Before string `json:"next_before"`
	}
	seen := map[string]bool{}
	args := `{}`
	for i := range 2 {
		r := status.Run(ctx, json.RawMessage(args))
		refs.Before = ""
		if r.Err != nil || len(r.Output) > 8192 || json.Unmarshal([]byte(r.Output), &refs) != nil || strings.Contains(r.Output, "hidden") || strings.Contains(r.Output, "private") || strings.Contains(r.Output, "body") || strings.Contains(r.Output, "inv-") || strings.Contains(r.Output, "�") {
			t.Fatal(r.Output, r.Err)
		}
		for _, cmd := range refs.Commands {
			if cmd.ID == "" || seen[cmd.ID] {
				t.Fatal("invalid or duplicate ID", cmd.ID)
			}
			seen[cmd.ID] = true
		}
		if (i == 0) != (refs.Before != "") {
			t.Fatal("invalid reference continuation", i)
		}
		args = fmt.Sprintf(`{"before":%q}`, refs.Before)
	}
	if len(seen) != len(ids) {
		t.Fatal("missing IDs", len(seen))
	}
	req := json.RawMessage(fmt.Sprintf(`{"command_id":%q,"find":"it here"}`, ids[0]))
	status.limit = func() tool.OutputLimit { return tool.OutputLimit{MaxLines: 1} }
	found := status.Run(ctx, req)
	var page tool.CommandOutput
	if found.Err != nil || json.Unmarshal([]byte(found.Output), &page) != nil || page.Output != "find it here\n" || page.Search == nil || page.Search.Match == nil {
		t.Fatal(found.Output, found.Err)
	}
	stop := CommandControlTool{Manager: m, Stop: true}
	if res := stop.Run(ctx, req); res.Err == nil {
		t.Fatal("stop accepted find")
	}
	for _, invalid := range []string{`null`, `{"find":"x"}`, `{"command_id":""}`, `{"cursor":2}`, `{"command_id":"x","before":"z"}`,
		fmt.Sprintf(`{"command_id":%q,"find":""}`, ids[0]), fmt.Sprintf(`{"command_id":%q,"find":"it\nhere"}`, ids[0]),
		fmt.Sprintf(`{"command_id":%q,"find":"hit","wait_ms":1}`, ids[0])} {
		if r := status.Run(ctx, json.RawMessage(invalid)); r.Err == nil {
			t.Fatal("invalid combination accepted", invalid)
		}
	}
	if _, err := status.PrepareAuthorization(ctx, req, "workspace", false); err != nil {
		t.Fatal(err)
	}
	allow = false
	if !status.OwnsCall(ctx, req) || !status.OwnsCall(ctx, json.RawMessage(`{}`)) || status.OwnsCall(ctx, json.RawMessage(`{"command_id":"remote"}`)) {
		t.Fatal("dispatch ownership followed authorization")
	}
	if res := status.Run(ctx, req); res.Err == nil || res.Output != "" {
		t.Fatal("authorization not rechecked", res)
	}
	if r := status.Run(ctx, json.RawMessage(`{}`)); r.Err != nil || r.Output != `{"commands":[]}` {
		t.Fatal("denied IDs returned", r.Output, r.Err)
	}
}
