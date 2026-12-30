package core

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
)

type checkpointProvider struct {
	scriptedHostProvider
	failure  error
	attempts int
}

func (p *checkpointProvider) ProtocolCapabilities() model.ProtocolCapabilities {
	return model.ProtocolCapabilities{Compaction: model.CompactionSupport{Explicit: true}, CompactionByDefault: true}
}
func (p *checkpointProvider) CompactResponse(ctx context.Context, r model.ModelRequest, profile model.ModelProfile) (*model.ModelResponse, error) {
	p.attempts++
	if p.failure != nil {
		return nil, p.failure
	}
	return &model.ModelResponse{Model: r.Model, Status: "completed", Output: []model.ResponseOutputItem{model.OutputCompaction{EncryptedContent: "synthetic-checkpoint"}}, Usage: model.ResponseUsage{InputTokens: 1200, OutputTokens: 80, TotalTokens: 1280}}, nil
}

type failedCheckpointWrite struct{ storage.SessionData }

func (failedCheckpointWrite) UpdateConversation(context.Context, string, string, json.RawMessage, json.RawMessage, string, json.RawMessage) error {
	return errors.New("injected checkpoint commit failure")
}

func TestManualCheckpointCommitAndFallback(t *testing.T) {
	for _, test := range []struct {
		name            string
		failure         error
		rollback, local bool
	}{
		{"committed", nil, false, false}, {"storage", nil, true, false},
		{"unsupported", model.ErrCompactionUnsupported, false, true},
		{"gateway", &model.RequestError{StatusCode: 502}, true, false},
		{"authentication", &model.RequestError{StatusCode: 401}, true, false},
		{"canceled", context.Canceled, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := &checkpointProvider{failure: test.failure}
			p.responses = []*model.ModelResponse{hostTextResponse("Keep the earlier decision.")}
			c := newProgrammaticCore(t, p)
			ctx := t.Context()
			history := model.NewResponseInputItems(
				model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("first")},
				model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText(strings.Repeat("older detail ", 2500))},
				model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("second")})
			original, err := c.CreateSession(ctx, mustJSON(t, history))
			if err != nil {
				t.Fatal(err)
			}
			if test.name == "storage" {
				c.sessions = failedCheckpointWrite{c.sessions}
			}
			result, err := c.Compact(ctx, original.ID)
			if (err != nil) != test.rollback || p.attempts != 1 || (p.requests > 0) != test.local {
				t.Fatalf("calls=%d summaries=%d err=%v", p.attempts, p.requests, err)
			}
			saved, err := c.getSession(ctx, original.ID)
			if err != nil {
				t.Fatal(err)
			}
			if string(saved.History) != string(original.History) {
				t.Fatal("transcript changed")
			}
			if test.rollback {
				if result.Compacted {
					t.Fatal("failed checkpoint reported as installed")
				}
				if string(saved.ModelContext) != string(original.ModelContext) || string(saved.AgentContext) != string(original.AgentContext) || saved.ModelContextKey != original.ModelContextKey {
					t.Fatal("installed unsuccessful checkpoint")
				}
				return
			}
			if !result.Compacted || (result.Backend == "server") == test.local || (result.Fallback == "server_unsupported") != test.local {
				t.Fatalf("unexpected result %s %s", result.Backend, result.Strategy)
			}
			if !test.local && (!strings.Contains(string(saved.ModelContext), "synthetic-checkpoint") || saved.ModelContextKey == "" || saved.SessionUsage.Input != 1200) {
				t.Fatal("missing context binding or usage")
			}
		})
	}
}

// This provider carries a cursor and a portable text fallback. It has no
// Responses compaction item, endpoint, tool schema or protocol adapter.
type cursorProvider struct {
	scriptedHostProvider
	checkpoints int
}

func (*cursorProvider) ProtocolCapabilities() model.ProtocolCapabilities {
	return model.ProtocolCapabilities{Compaction: model.CompactionSupport{Explicit: true}}
}

func (p *cursorProvider) CompactResponse(_ context.Context, req model.ModelRequest, _ model.ModelProfile) (*model.ModelResponse, error) {
	p.checkpoints++
	encoded, _ := json.Marshal(req.Input)
	if strings.Contains(string(encoded), "live question") {
		return nil, errors.New("active input crossed boundary")
	}
	response := hostTextResponse("portable note")
	response.Model = req.Model
	response.ProviderContext = &model.ProviderContext{Protocol: "cursor-test", Payload: json.RawMessage(`{"position":123}`)}
	response.Usage = model.ResponseUsage{InputTokens: 9600, OutputTokens: 20, TotalTokens: 9620}
	return response, nil
}

func TestCursorProviderCompaction(t *testing.T) {
	for _, mode := range []string{"manual", "automatic"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			p := &cursorProvider{}
			p.responses = []*model.ModelResponse{hostTextResponse("one"), hostTextResponse("two")}
			cfg := Config{Workspace: t.TempDir(), StateDir: t.TempDir(),
				ModelConfig:    &model.Config{DefaultProfile: "cursor", Providers: map[string]model.ProviderConfig{"host": {Protocol: "cursor-test", ServerCompaction: true}}, Profiles: map[string]model.ModelProfile{"cursor": {Provider: "host", Model: "cursor-v1"}}},
				ModelProviders: map[string]model.Provider{"host": p}}
			open := func() *Core {
				c, err := newTestCore(cfg)
				if err != nil {
					t.Fatal(err)
				}
				return c
			}
			c := open()
			defer func() { c.Close(context.Background()) }()
			msg := func(role model.Role, text string) model.InputItem {
				return model.InputMessage{Role: role, Content: model.NewMessageText(text)}
			}
			history := model.NewResponseInputItems(msg(model.RoleUser, "early"), msg(model.RoleAssistant, strings.Repeat("long fixture ", 3000)), msg(model.RoleUser, "retain"), msg(model.RoleAssistant, "ok"))
			saved, err := c.CreateSession(ctx, mustJSON(t, history))
			if err != nil {
				t.Fatal(err)
			}
			if err := c.SetSessionSettings(ctx, saved.ID, SessionSettings{ModelProfile: "cursor", ContextWindow: new(int64(40000)), ReserveOutputTokens: new(int64(1024)), AutoCompact: new(true), AutoCompactThreshold: new(0.15)}); err != nil {
				t.Fatal(err)
			}
			if mode == "manual" {
				result, err := c.Compact(ctx, saved.ID)
				if err != nil || result.Backend != "server" || !result.Compacted {
					t.Fatalf("manual: %v %s", err, result.Backend)
				}
			}
			for i, question := range []string{"live question", "follow up"} {
				if i == 1 || mode == "manual" {
					if err := c.Shutdown(ctx); err != nil {
						t.Fatal(err)
					}
					c = open()
				}
				result, err := c.RunTask(ctx, TaskRequest{SessionID: saved.ID, Input: mustSettingsTaskInput(t, question)})
				if err != nil || result.Status != TaskCompleted {
					t.Fatalf("turn %d: %s %v", i, result.Status, err)
				}
				raw := string(mustJSON(t, p.seenRequests[i].Input))
				if strings.Count(raw, `"position":123`) != 1 || !strings.Contains(raw, "portable note") || strings.Contains(raw, "long fixture") || !strings.Contains(raw, question) {
					t.Fatal("cursor window lost or replayed twice")
				}
			}
			end, err := c.GetSession(ctx, saved.ID)
			if err != nil || p.checkpoints != 1 || !strings.Contains(string(end.History), "long fixture") || strings.Contains(string(end.History), "position") || len(end.UsageRequests) != 3 || end.UsageRequests[0].Purpose != UsagePurposeCompaction {
				t.Fatal("transcript or usage mismatch")
			}
		})
	}
}
