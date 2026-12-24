package cli

import (
	"bufio"
	"bytes"
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/afterlune/lune/app/extensions/workflow/goals"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/ext"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

type goalCLIProvider struct{ calls atomic.Int32 }

func (*goalCLIProvider) Name() string { return "host" }
func (p *goalCLIProvider) CreateResponse(context.Context, publicmodel.ModelRequest, publicmodel.ModelProfile) (*publicmodel.ModelResponse, error) {
	call := p.calls.Add(1)
	if call == 2 {
		return &publicmodel.ModelResponse{Status: "completed", Output: []publicmodel.ResponseOutputItem{publicmodel.OutputFunctionCall{CallID: "done", Name: "update_goal", Arguments: `{"status":"complete","reason":"Everything verified"}`}}}, nil
	}
	text := "First round progress"
	if call > 2 {
		text = "Final goal answer"
	}
	return &publicmodel.ModelResponse{Status: "completed", Output: []publicmodel.ResponseOutputItem{publicmodel.OutputMessage{Role: publicmodel.RoleAssistant, Content: []publicmodel.OutputContentPart{publicmodel.OutputText{Text: text}}}}}, nil
}
func (p *goalCLIProvider) StreamResponse(ctx context.Context, request publicmodel.ModelRequest, profile publicmodel.ModelProfile, _ func(publicmodel.ModelStreamEvent) error) (*publicmodel.ModelResponse, error) {
	return p.CreateResponse(ctx, request, profile)
}

func TestCLIGoalCreatesDraftAndPrintsAllRounds(t *testing.T) {
	p := &goalCLIProvider{}
	goalMgr := goals.NewManager(nil)
	client, err := core.New(core.Config{Workspace: t.TempDir(), Tools: []publictool.Registration{goalMgr.Store().Registration()}, ContextContributors: []ext.ContextContributor{goals.Contributor{Store: goalMgr.Store()}}, CompletionHooks: []core.CompletionHook{func(ctx context.Context, in core.CompletionInput) (*core.CompletionChange, error) {
		return goalMgr.CompleteTurn(ctx, in, true)
	}}, ModelConfig: &publicmodel.Config{
		Providers:      map[string]publicmodel.ProviderConfig{"host": {Protocol: publicmodel.ProtocolResponses}},
		Profiles:       map[string]publicmodel.ModelProfile{"main": {Provider: "host", Model: "test"}},
		DefaultProfile: "main",
	}, ModelProviders: map[string]publicmodel.Provider{"host": p}})
	if err != nil {
		t.Fatal(err)
	}
	goalMgr.SetHost(client)
	t.Cleanup(func() {
		if err := client.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	var stdout, stderr bytes.Buffer
	input := "/goal\n/goal Finish all requirements\n/goal\n/status\n/goal clear\n/exit\n"
	if err := runCoreChatLoop(coreCLIApplication{Core: client}, bufio.NewReader(strings.NewReader(input)), &stdout, &stderr, nil); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"No goal is set", "First round progress", "Final goal answer", "Goal: complete", "Goal cleared"} {
		if !strings.Contains(stdout.String(), text) {
			t.Fatalf("missing %q in %s; stderr=%s", text, stdout.String(), stderr.String())
		}
	}
	if p.calls.Load() != 3 {
		t.Fatalf("calls=%d, want 3", p.calls.Load())
	}
	sessions, err := client.ListSessions(t.Context(), 10, false)
	if err != nil || len(sessions) != 1 {
		t.Fatalf("sessions=%v err=%v", sessions, err)
	}
	if strings.Contains(string(sessions[0].History), "Continue making concrete progress") {
		t.Fatal("internal continuation leaked into user transcript")
	}
}

func TestCLIGoalPauseAndResume(t *testing.T) {
	p := &goalCLIProvider{}
	goalMgr := goals.NewManager(nil)
	client, err := core.New(core.Config{Workspace: t.TempDir(), Tools: []publictool.Registration{goalMgr.Store().Registration()}, ContextContributors: []ext.ContextContributor{goals.Contributor{Store: goalMgr.Store()}}, CompletionHooks: []core.CompletionHook{func(ctx context.Context, in core.CompletionInput) (*core.CompletionChange, error) {
		return goalMgr.CompleteTurn(ctx, in, true)
	}}, ModelConfig: &publicmodel.Config{
		Providers:      map[string]publicmodel.ProviderConfig{"host": {Protocol: publicmodel.ProtocolResponses}},
		Profiles:       map[string]publicmodel.ModelProfile{"main": {Provider: "host", Model: "test"}},
		DefaultProfile: "main",
	}, ModelProviders: map[string]publicmodel.Provider{"host": p}})
	if err != nil {
		t.Fatal(err)
	}
	goalMgr.SetHost(client)
	t.Cleanup(func() {
		if err := client.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	var stdout, stderr bytes.Buffer
	input := "/goal Initial task\n/goal pause\n/goal resume\n/exit\n"
	if err := runCoreChatLoop(coreCLIApplication{Core: client}, bufio.NewReader(strings.NewReader(input)), &stdout, &stderr, nil); err != nil {
		t.Fatal(err)
	}
	output := stdout.String()
	if strings.Count(output, "Goal: active") < 2 || !strings.Contains(output, "Goal: blocked") {
		t.Fatalf("expected /goal resume to restart the paused goal; got stdout=%s", output)
	}
}
