package app

import (
	"context"
	"io"
	"testing"
	"time"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/tool"
)

type oneShotModeProvider struct {
	burstOneShotProvider
	got chan string
}

func (p *oneShotModeProvider) CreateResponse(ctx context.Context, r model.ModelRequest, m model.ModelProfile) (*model.ModelResponse, error) {
	p.got <- tool.PermissionModeFromContext(ctx)
	return p.burstOneShotProvider.CreateResponse(ctx, r, m)
}

func (p *oneShotModeProvider) StreamResponse(ctx context.Context, r model.ModelRequest, m model.ModelProfile, cb func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	return p.CreateResponse(ctx, r, m)
}

func TestOneShotExistingSessionCeiling(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	p := &oneShotModeProvider{burstOneShotProvider{count: 3}, make(chan string, 1)}
	c, e := core.New(core.Config{
		Workspace: t.TempDir(), StateDir: t.TempDir(),
		ModelConfig:    &model.Config{Providers: map[string]model.ProviderConfig{"host": {Protocol: "responses"}}, Profiles: map[string]model.ModelProfile{"main": {Provider: "host", Model: "mock"}}, DefaultProfile: "main"},
		ModelProviders: map[string]model.Provider{"host": p},
	})
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close(context.Background())
	ss, e := c.CreateSession(ctx, nil)
	if e != nil {
		t.Fatal(e)
	}
	for _, tc := range []struct{ stored, flag, want core.PermissionMode }{
		{core.PermissionWorkspace, core.PermissionReadOnly, core.PermissionReadOnly},
		{core.PermissionFullAccess, "", core.PermissionWorkspace},
		{core.PermissionReadOnly, "", core.PermissionReadOnly},
		{core.PermissionReadOnly, core.PermissionWorkspace, core.PermissionWorkspace},
	} {
		if e = c.SetSessionPermissionMode(ctx, ss.ID, tc.stored); e != nil {
			t.Fatal(e)
		}
		if e = RunOneShot(c, "no action", CLIFlags{SessionID: ss.ID, PermissionMode: tc.flag}, io.Discard, io.Discard); e != nil {
			t.Fatal(e)
		}
		got := <-p.got
		if got != string(tc.want) {
			t.Errorf("saved=%q flag=%q effective=%q want %q", tc.stored, tc.flag, got, tc.want)
		}
		saved, err := c.SessionMetadata(ctx, ss.ID)
		if err != nil || saved.Settings.PermissionMode != string(tc.stored) {
			t.Fatal("saved permission changed", err)
		}
	}
}
