package core

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	m "github.com/afterlune/lune/app/internal/host/model"
	tool "github.com/afterlune/lune/app/internal/host/tool"
)

type localNoticeTool struct{ hostEchoTool }

func (p *localNoticeTool) Run(context.Context, json.RawMessage) tool.Result {
	return tool.Result{Output: "visible", TranscriptOnly: []m.ContentPart{m.InputText{Text: "LOCAL_PRESENTATION_SENTINEL"}}}
}

func TestPresentationIsolation(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		for _, path := range []string{"original", "fork", "switch", "rewind"} {
			t.Run(backend+"/"+path, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
				defer cancel()
				p := &scriptedHostProvider{responses: []*m.ModelResponse{hostToolCallResponse("a", "host_echo", "{}"), hostTextResponse("one"), hostTextResponse("two"), hostTextResponse("three")}}
				cfg := runtimeTestConfig(t.TempDir(), t.TempDir(), p)
				if backend == "sqlite" {
					db, err := sqlite.Open(ctx, cfg.StateDir, sqlite.Options{})
					if err != nil {
						t.Fatal(err)
					}
					defer db.Close()
					cfg.SessionStore = db.Session()
					cfg.LeaseGuard = db
				}
				cfg.Tools = []tool.Registration{{Tool: &localNoticeTool{}, Metadata: tool.Metadata{Category: tool.Category{Name: "host", Description: "mock"}, AlwaysVisible: true, PermissionClass: tool.PermissionWorkspaceRead, ReadOnly: true}}}
				c, e := newRuntimeTestCore(cfg)
				if e != nil {
					t.Fatal(e)
				}
				defer c.Close(context.Background())
				s, e := c.CreateSession(ctx, nil)
				if e != nil {
					t.Fatal(e)
				}
				run := func(x, model string) {
					if res, err := c.RunTask(ctx, TaskRequest{SessionID: s.ID, Input: mustSettingsTaskInput(t, x), Model: model}); err != nil || res.Status != TaskCompleted {
						t.Fatal(res.Status, err)
					}
				}
				run("initial", "")
				has := func(data []byte) bool { return bytes.Contains(data, []byte("LOCAL_PRESENTATION_SENTINEL")) }
				local, e := c.GetSession(ctx, s.ID)
				if e != nil || !has(local.History) {
					t.Fatal("no marker in transcript", e)
				}
				visible, err := local.PortableTranscript()
				if err != nil || has(visible) || !bytes.Contains(visible, []byte("visible")) {
					t.Fatal("incorrect handoff", err)
				}
				next := ""
				switch path {
				case "fork":
					s, e = c.ForkSession(ctx, s.ID)
					if e != nil {
						t.Fatal(e)
					}
				case "switch":
					next = "alternate"
				case "rewind":
					run("other", "")
					_, e = c.RewindSession(ctx, s.ID, 1)
					if e != nil {
						t.Fatal(e)
					}
				}
				run("follow", next)
				for i, req := range p.seenRequests {
					raw, _ := json.Marshal(req.Input)
					if has(raw) {
						t.Errorf("presentation-only marker was passed to model on request %d", i+1)
					}
				}
			})
		}
	}
}

func TestIncompleteResponsePauses(t *testing.T) {
	for _, call := range []bool{false, true} {
		tt := &hostEchoTool{}
		r := hostTextResponse("partial answer")
		if call {
			r.Output = append(r.Output, m.OutputFunctionCall{CallID: "a", Name: "host_echo", Arguments: "{}"})
		}
		r.Status = "incomplete"
		r.IncompleteDetails = &m.IncompleteDetails{Reason: "max_output_tokens"}
		p := &scriptedHostProvider{responses: []*m.ModelResponse{r, hostTextResponse("done")}}
		c := newProgrammaticCore(t, p, tool.Registration{Tool: tt, Metadata: tool.Metadata{Category: tool.Category{Name: "host", Description: "mock"}, AlwaysVisible: true, PermissionClass: tool.PermissionWorkspaceWrite}})
		if e := c.SetPermissionMode(PermissionWorkspace); e != nil {
			t.Fatal(e)
		}
		s, e := c.CreateSession(t.Context(), nil)
		if e != nil {
			t.Fatal(e)
		}
		r1, e := c.RunTask(t.Context(), TaskRequest{SessionID: s.ID, Input: mustSettingsTaskInput(t, "demo")})
		t.Logf("provider said incomplete; call=%t, result=%s, err=%v, mock tool count=%d", call, r1.Status, e, tt.calls)
		if r1.Status != TaskPaused || tt.calls != 0 || len(p.seenRequests) != 1 {
			t.Fatal("truncated model response accepted")
		}
		state, ok, err := c.checkpoints.PendingStateFor(t.Context(), s.ID)
		if err != nil || !ok || state.ModelFailure == nil {
			t.Fatal("missing model recovery", err)
		}
		transcript, _ := json.Marshal(state.Transcript)
		if !bytes.Contains(transcript, []byte("partial answer")) || bytes.Contains(transcript, []byte("host_echo")) {
			t.Fatalf("incomplete exchange recorded incorrectly: %s", transcript)
		}
		if res, err := c.ResumeTask(t.Context(), s.ID); err != nil || res.Status != TaskCompleted || len(p.seenRequests) != 2 || tt.calls != 0 {
			t.Fatal("bad retry", res.Status, err)
		}
		raw, _ := json.Marshal(p.seenRequests[1].Input)
		if bytes.Contains(raw, []byte("partial answer")) {
			t.Fatal("partial reply leaked into next request")
		}
	}
}
