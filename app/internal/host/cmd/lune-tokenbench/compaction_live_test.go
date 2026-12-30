package main

import (
	"context"
	"encoding/json"
	"flag"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/modelauth"
	"github.com/afterlune/lune/app/internal/settings"
)

var liveCompactionModel = flag.String("live-compaction-model", "", "paid synthetic comparison against a connected ChatGPT model")

// Explicitly paid, synthetic only. Each subtest gets its own SQLite store,
// no workspace tools, one model attempt and no saved account changes.
func TestLiveCompaction(t *testing.T) {
	name := *liveCompactionModel
	if name == "" {
		t.Skip("set -live-compaction-model to a connected ChatGPT model to spend real model usage")
	}
	store, err := settings.OpenUser()
	if err != nil {
		t.Fatal("cannot open account settings")
	}
	defer store.Close()
	m := modelauth.New(store)
	accounts, err := m.Accounts(t.Context())
	if err != nil {
		t.Fatal("cannot read model catalog")
	}
	var cfg model.Config
	m.Apply(&cfg, accounts, false)
	id := ""
	for key, p := range cfg.Profiles {
		if p.Model == name && !p.Unavailable && strings.HasPrefix(p.Provider, "chatgpt:") {
			if id != "" {
				t.Fatal("ambiguous account")
			}
			id = key
		}
	}
	if id == "" {
		t.Fatal("model not in connected ChatGPT catalog")
	}
	cfg.DefaultProfile = id
	t.Run("tool", func(t *testing.T) {
		p := cfg.Profiles[id]
		provider, err := m.Adapter().NewProvider(p.Provider, cfg.Providers[p.Provider])
		if err != nil {
			t.Fatal("account unavailable")
		}
		checkRepeatedTrigger(t, provider, p)
	})
	for _, mode := range []string{"manual", "automatic", "local"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			workspace, state := t.TempDir(), t.TempDir()
			open := func() (*core.Core, func()) {
				db, err := sqlite.Open(ctx, state, sqlite.Options{Exclusive: true})
				if err != nil {
					t.Fatal("open store")
				}
				config := core.Config{
					Workspace: workspace, StateDir: state, SessionStore: db.Session(), LeaseGuard: db, WorkspaceCoordinator: db,
					Logger: slog.New(slog.DiscardHandler), ModelConfig: &cfg, ProtocolAdapters: []model.ProtocolAdapter{m.Adapter()}, PermissionCeiling: core.PermissionReadOnly,
				}
				if mode == "local" {
					// Hide only the checkpoint capability from the same account provider.
					key := cfg.Profiles[id].Provider
					provider, err := m.Adapter().NewProvider(key, cfg.Providers[key])
					if err != nil {
						db.Close()
						t.Fatal("control provider unavailable")
					}
					config.ModelProviders = map[string]model.Provider{key: struct {
						model.Provider
						model.PromptCacheProvider
					}{provider, provider.(model.PromptCacheProvider)}}
				}
				host, err := core.New(config)
				if err != nil {
					db.Close()
					t.Fatalf("host setup: %T", err)
				}
				return host, func() { host.Close(context.Background()); db.Close() }
			}
			host, closeHost := open()
			defer func() { closeHost() }()
			fixture := retentionScenario(true)
			saved, err := host.CreateSession(ctx, fixture.History)
			if err != nil {
				t.Fatal("cannot seed conversation")
			}
			opts := core.SessionSettings{ModelProfile: id, PermissionMode: string(core.PermissionReadOnly), ContextWindow: new(int64(24576)), ReserveOutputTokens: new(int64(2048)), AutoCompact: new(mode != "manual"), AutoCompactThreshold: new(0.15)}
			if err := host.SetSessionSettings(ctx, saved.ID, opts); err != nil {
				t.Fatal("cannot configure synthetic session")
			}
			if mode == "manual" {
				result, err := host.Compact(ctx, saved.ID)
				if err != nil || !result.Compacted || result.Backend != "server" {
					t.Fatalf("manual checkpoint: %T %s", err, result.Strategy)
				}
				closeHost()
				host, closeHost = open()
			}
			input, _ := core.NewTaskInput(fixture.Turns[0].Task)
			turn, runErr := host.RunTask(ctx, core.TaskRequest{SessionID: saved.ID, Input: input, NoInteractiveDecisions: true, Execution: core.ExecutionOptions{TokenBudget: caseBudget, ModelMaxAttempts: 1}})
			journal, err := readJournal(ctx, state)
			if err != nil {
				t.Fatal("no journal")
			}
			for _, r := range journal.Requests {
				if r.Model != name || !r.Available || r.Failed || r.Usage.InputTokens == 0 {
					t.Error("unconfirmed usage or unexpected model")
				}
				t.Logf("%s %s %s input=%d hit=%d output=%d ms=%d", r.Model, mode, r.Purpose, r.Usage.InputTokens, r.Usage.InputTokensDetails.CachedTokens, r.Usage.OutputTokens, r.Timing.RequestDurationMs)
			}
			if runErr != nil || turn.Status != core.TaskCompleted {
				t.Fatalf("turn failed: %T %s", runErr, turn.Status)
			}
			var response model.ModelResponse
			if json.Unmarshal(turn.Response, &response) != nil {
				t.Fatal("no response")
			}
			var answer string
			for _, it := range response.Output {
				if msg, ok := it.(model.OutputMessage); ok {
					for _, part := range msg.Content {
						if text, ok := part.(model.OutputText); ok {
							answer += text.Text
						}
					}
				}
			}
			stored, err := host.GetSession(ctx, saved.ID)
			if err != nil || !hasFixtureHistory(string(stored.History)) {
				t.Error("missing original transcript")
			}
			if hasFixtureHistory(string(stored.ModelContext)) {
				t.Error("raw history still present")
			}
			if strings.Contains(string(stored.ModelContext), `"type":"compaction"`) != (mode != "local") {
				t.Error("unexpected checkpoint type")
			}
			if mode == "local" && strings.Contains(string(stored.ModelContext), historyMarker) {
				t.Log("summary mentioned fixture label")
			}
			if !scoreAnswer(retentionFacts, answer, true).Correct {
				t.Error("contract recall failed")
			}
			if len(journal.Requests) != 2 || journal.Requests[0].Purpose != core.UsagePurposeCompaction || journal.Requests[1].Usage.InputTokens >= journal.Requests[0].Usage.InputTokens {
				t.Fatal("unexpected history treatment")
			}
		})
	}
}

// No tool is executed. The model must recover the contract from the second
// checkpoint and supply it as an argument to a freshly declared function.
func checkRepeatedTrigger(t *testing.T, provider model.Provider, profile model.ModelProfile) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	var history model.ResponseInput
	if err := json.Unmarshal(retentionScenario(true).History, &history); err != nil {
		t.Fatal(err)
	}
	definition := model.InputAdditionalTools{Role: model.RoleDeveloper, Tools: []model.ResponseTool{
		model.FunctionTool{Name: "verify_contract", Description: "Verify a release|region|rate string", Parameters: json.RawMessage(`{"type":"object","properties":{"contract":{"type":"string"}},"required":["contract"]}`)},
	}}
	req := model.ModelRequest{Model: profile.Model}
	for i := 0; i < 2; i++ {
		req.Input = model.NewResponseInputItems(append(history.Items, definition)...)
		r, err := provider.(model.CompactionProvider).CompactResponse(ctx, req, profile)
		if err != nil || !r.Complete() || len(r.Output) != 1 {
			t.Fatalf("checkpoint %d: %T", i, err)
		}
		if _, ok := r.Output[0].(model.OutputCompaction); !ok {
			t.Fatal("missing checkpoint")
		}
		t.Logf("round %d input=%d output=%d", i, r.Usage.InputTokens, r.Usage.OutputTokens)
		raw, err := json.Marshal(r.Output)
		if err != nil || json.Unmarshal(raw, &history) != nil {
			t.Fatal("checkpoint replay failed")
		}
		if i == 0 {
			history.Items = append(history.Items, model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("Keep the latest contract unchanged. " + strings.Repeat("No new releases. ", 300))}, model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText("Recorded.")})
		}
	}
	req.Input = model.NewResponseInputItems(append(history.Items, definition, model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("Call verify_contract with the latest release|region|rate. Do not output text.")})...)
	r, err := provider.CreateResponse(ctx, req, profile)
	if err != nil || !r.Complete() {
		t.Fatalf("replay: %T", err)
	}
	t.Logf("tool input=%d output=%d", r.Usage.InputTokens, r.Usage.OutputTokens)
	for _, it := range r.Output {
		if call, ok := it.(model.OutputFunctionCall); ok && call.Name == "verify_contract" {
			var args struct{ Contract string }
			if json.Unmarshal([]byte(call.Arguments), &args) == nil && args.Contract == retentionFacts {
				return
			}
		}
	}
	t.Fatal("missing correct tool invocation")
}
