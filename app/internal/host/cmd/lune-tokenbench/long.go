package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	modeladapters "github.com/afterlune/lune/app/adapters/model"
	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	"github.com/afterlune/lune/app/internal/filelock"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/tools"
)

const (
	reportVersion     = 2
	caseBudget        = 100_000
	caseTimeout       = 10 * time.Minute
	pressureWindow    = int64(16384)
	pressureReserve   = int64(2048)
	pressureThreshold = 0.8
)

type longSuite struct {
	runner string
	labRuntime
	project core.ProjectConfig
	report  benchmarkReport
}

func fingerprint(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	} // only fixed, JSON-serializable benchmark contracts
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

// Host configurations also contain UI preferences, instructions and extension
// state. Give the isolated host just the selected route and its context limits.
func suiteProject(live bool, path, name string) (core.ProjectConfig, error) {
	p := core.DefaultProjectConfig()
	if !live {
		p.Models.Providers["offline"] = model.ProviderConfig{Protocol: model.ProtocolResponses}
		p.Models.Profiles["offline"] = model.ModelProfile{Provider: "offline", Model: "script", ContextWindow: 1000000}
		p.Models.DefaultProfile = "offline"
		return p, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return p, err
	}
	in := core.DefaultProjectConfig()
	if json.Unmarshal(b, &in) != nil {
		return p, errors.New("invalid benchmark configuration")
	}
	if name == "" {
		name = in.Models.DefaultProfile
	}
	m, ok := in.Models.Profiles[name]
	if !ok {
		return p, errors.New("benchmark profile not configured")
	}
	provider, ok := in.Models.Providers[m.Provider]
	if !ok || strings.TrimSpace(provider.APIKey) == "" {
		return p, errors.New("the selected provider has no configured credential")
	}
	p.Models.DefaultProfile = name
	p.Models.Profiles[name] = m
	p.Models.Providers[m.Provider] = provider
	p.Runtime.ContextWindow = in.Runtime.ContextWindow
	p.Runtime.AutoCompact = in.Runtime.AutoCompact
	p.Runtime.AutoCompactThreshold = in.Runtime.AutoCompactThreshold
	p.Runtime.ReserveOutputTokens = in.Runtime.ReserveOutputTokens
	return p, p.Validate()
}

func newLongSuite(ctx context.Context, live bool, config, profile, helper string, repeat int) (longSuite, error) {
	project, err := suiteProject(live, config, profile)
	if err != nil {
		return longSuite{}, err
	}
	lab, err := checkRuntime(ctx, helper)
	if err != nil {
		return longSuite{}, err
	}
	profile = project.Models.DefaultProfile
	m := project.Models.Profiles[profile]
	p := project.Models.Providers[m.Provider]
	report := benchmarkReport{Version: reportVersion, Suite: "long", Strategy: "baseline", Live: live, Repeats: repeat, Profile: profile, Provider: m.Provider, Protocol: p.Protocol, Model: m.Model, TokenBudget: caseBudget, TimeoutSeconds: int64(caseTimeout / time.Second), CreatedAt: time.Now().UTC()}
	if !live {
		report.Protocol = "replay"
	}
	report.Contract = fingerprint([]any{longScenarios(), project.Runtime, m, p.Protocol, p.BaseURL, p.ServerCompaction, pressureWindow, pressureReserve, pressureThreshold, caseBudget, caseTimeout})
	// A resumed report may span builds. Record the runner per trial so
	// a mixed experiment cannot silently change the default.
	exe, err := os.Executable()
	if err != nil {
		return longSuite{}, err
	}
	file, err := os.Open(exe)
	if err != nil {
		return longSuite{}, err
	}
	defer file.Close()
	digest := sha256.New()
	if _, err := io.Copy(digest, file); err != nil {
		return longSuite{}, err
	}
	return longSuite{labRuntime: lab, project: project, report: report, runner: fmt.Sprintf("%x", digest.Sum(nil))}, nil
}

type labHost struct {
	*core.Core
	db  *sqlite.Store
	set *tools.Toolset
}

func (h *labHost) close() error {
	if h == nil {
		return nil
	}
	ctx := context.Background()
	return errors.Join(h.Core.Close(ctx), h.set.Close(ctx), h.db.Close())
}

func (s longSuite) open(ctx context.Context, e labExecutor, state string, replay *scenarioReplay) (*labHost, error) {
	db, err := sqlite.Open(ctx, state, sqlite.Options{Exclusive: true})
	if err != nil {
		return nil, err
	}
	set, err := tools.NewToolset(tools.ToolsetOptions{Workspace: e.workspace, StateDir: state, CommandExecutor: e})
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	available, err := fixtureTools(set, e.workspace, true)
	if err != nil {
		_ = set.Close(ctx)
		_ = db.Close()
		return nil, err
	}
	cfg := core.Config{Logger: slog.New(slog.DiscardHandler), Workspace: e.workspace, StateDir: state, ProjectConfig: &s.project, Tools: available,
		SessionStore: db.Session(), LeaseGuard: db, PermissionCeiling: core.PermissionWorkspace, PermissionPolicy: set.PermissionPolicy(nil), ProtocolAdapters: modeladapters.Adapters()}
	if s.report.Paired {
		cfg.ContextCompactor = trialCompactor{s.report.Strategy == "prune"}
	}
	var client *core.Core
	if !s.report.Live {
		cfg.ModelProviders = map[string]model.Provider{replay.Name(): replay}
	} else {
		cfg.SessionStore = labStore{db.Session()}
		cfg.WorkspaceCoordinator = db
		// The terminal transaction releases reservations. Validate the
		// evidence while the complete execution ledger still exists.
		cfg.CompletionHooks = []core.CompletionHook{func(ctx context.Context, in core.CompletionInput) (*core.CompletionChange, error) {
			if in.Status != core.TaskCompleted {
				return nil, nil
			}
			u, ok, err := client.ExecutionUsage(ctx, in.SessionID, in.ExecutionID)
			if err != nil {
				return nil, err
			}
			if !ok || u.Requests == 0 || u.Measured != u.Requests || u.EstimatedInput != 0 {
				return nil, errors.New("missing benchmark usage evidence")
			}
			return nil, nil
		}}
	}
	client, err = core.New(cfg)
	if err != nil {
		_ = set.Close(ctx)
		_ = db.Close()
		return nil, err
	}
	return &labHost{Core: client, db: db, set: set}, nil
}

func (s longSuite) settings(task scenario) core.SessionSettings {
	settings := core.SessionSettings{ModelProfile: s.report.Profile, PermissionMode: string(core.PermissionWorkspace), ReasoningEffort: s.report.Reasoning}
	if task.pressure() {
		window, reserve, ratio, auto := pressureWindow, pressureReserve, pressureThreshold, true
		settings.ContextWindow, settings.ReserveOutputTokens, settings.AutoCompactThreshold, settings.AutoCompact = &window, &reserve, &ratio, &auto
	}
	return settings
}

func (s longSuite) run(parent context.Context, task scenario, n int) (c caseReport, runErr error) {
	c = caseReport{Runner: s.runner, ID: task.ID, Repeat: n, Provider: s.report.Provider, Protocol: s.report.Protocol, Model: s.report.Model, Status: "failed", Contract: fingerprint(task), Group: "daily"}
	if s.report.Live {
		c.Admission = "measured-prefix"
	}
	if task.pressure() {
		c.Group = "pressure"
	}
	dir, err := os.MkdirTemp("", "lune-long-")
	if err != nil {
		return c, err
	}
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithTimeout(parent, caseTimeout)
	defer cancel()
	e, err := s.executor(dir, "project")
	if err != nil {
		return c, err
	}
	if err := installFiles(e.workspace, task.Files); err != nil {
		return c, err
	}
	state := filepath.Join(dir, "state")
	replay := &scenarioReplay{scenario: task}
	host, err := s.open(ctx, e, state, replay)
	if err != nil {
		return c, err
	}
	defer func() { runErr = errors.Join(runErr, host.close()) }()
	history := task.History
	if len(history) == 0 {
		history = json.RawMessage("null")
	}
	session, err := host.CreateSession(ctx, history)
	if err != nil {
		return c, err
	}
	if err := host.SetSessionSettings(ctx, session.ID, s.settings(task)); err != nil {
		return c, err
	}
	turns := make(map[string]int)
	for index, step := range task.Turns {
		if !s.report.Live {
			replay.begin(index)
		}
		input, err := core.NewTaskInput(step.Task)
		if err != nil {
			return c, err
		}
		limit := int64(0)
		if s.report.Live {
			limit = caseBudget - c.Usage.Total
			if limit <= 0 {
				c.ErrorType = "token_budget"
				break
			}
		}
		start := time.Now()
		if index == 1 && task.Restart {
			if err := host.close(); err != nil {
				return c, err
			}
			host, err = s.open(ctx, e, state, replay)
			if err != nil {
				return c, err
			}
			c.Restarted = true
		}
		result, turnErr := host.RunTask(ctx, core.TaskRequest{SessionID: session.ID, Input: input, NoInteractiveDecisions: true,
			Execution: core.ExecutionOptions{MaxSteps: 20, TokenBudget: limit, ModelMaxAttempts: 1}})
		c.DurationMillis += time.Since(start).Milliseconds()
		c.Turns++
		turns[result.ExecutionID] = index + 1
		journal, err := readJournal(context.Background(), state)
		if err != nil {
			return c, err
		}
		if err := c.observeJournal(journal, turns); err != nil {
			return c, err
		}
		if turnErr != nil || result.Status != core.TaskCompleted {
			c.ErrorType = "turn_failed"
			if result.ModelFailure != nil {
				c.ErrorType = string(result.ModelFailure.Category)
				c.HTTPStatus = result.ModelFailure.StatusCode
			}
			if result.BudgetReason != "" {
				c.ErrorType = string(result.BudgetReason)
			}
			if ctx.Err() != nil {
				c.ErrorType = "timeout"
			}
			break
		}
		if s.report.Live && (!c.Measured || c.Usage.Total > caseBudget) {
			c.ErrorType = "unverified_or_exhausted_budget"
			break
		}
		checks, err := s.verify(ctx, e.workspace, task, index)
		if err != nil {
			if ctx.Err() != nil {
				c.ErrorType = "timeout"
				break
			}
			return c, err
		}
		c.Checks = append(c.Checks, checks...)
		if !checks[0].Passed {
			c.ErrorType = "fixture_changed"
			break
		}
	}
	if err := collectEvents(context.Background(), host.Core, session.ID, &c); err != nil {
		return c, err
	}
	if c.ErrorType == "" {
		c.Status = "completed"
	}
	c.Checks = append(c.Checks, checkResult{Description: "independent verification and successful command", Passed: c.Turns == len(task.Turns) && c.CommandsOK > 0})
	if task.pressure() {
		c.Checks = append(c.Checks, checkResult{Description: "exercised assigned compaction strategy", Passed: c.Compactions > 0 && (c.Pruned > 0) == (s.report.Strategy == "prune")})
	}
	return c, nil
}

func (s *longSuite) prepareReport(path string, resume bool) error {
	prev, err := readReport(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !resume {
		return errors.New("long report already exists; use --resume or another --out")
	}
	if !s.report.matches(prev) || s.report.Strategy != prev.Strategy {
		return errors.New("resume requires an identical benchmark contract and strategy")
	}
	if _, err = indexCases(prev.Cases); err != nil {
		return err
	}
	cases := longScenarios()
	if len(prev.Cases) > len(cases)*s.report.Repeats {
		return errors.New("long report has extra attempts")
	}
	for i, run := range prev.Cases {
		want := cases[i%len(cases)]
		if run.ID != want.ID || run.Repeat != 1+i/len(cases) || run.Contract != fingerprint(want) {
			return errors.New("long report has a missing or inconsistent run")
		}
	}
	s.report = prev
	return nil
}

func (s *longSuite) runNext(ctx context.Context, path string, task scenario, n int) error {
	for _, c := range s.report.Cases {
		if c.ID == task.ID && c.Repeat == n {
			if c.Contract != fingerprint(task) {
				return errors.New("changed benchmark task")
			}
			return nil
		}
	}
	// Persist intent first. An interrupted attempt may have been billed.
	index := len(s.report.Cases)
	s.report.Cases = append(s.report.Cases, caseReport{ID: task.ID, Repeat: n, Contract: fingerprint(task), Status: "interrupted"})
	if err := saveReport(path, s.report); err != nil {
		return err
	}
	r, err := s.run(ctx, task, n)
	if err != nil {
		return err
	}
	s.report.Cases[index] = r
	if err = saveReport(path, s.report); err != nil {
		return err
	}
	fmt.Printf("%s %d/%d %s status=%s failure=%s passed=%t turns=%d commands=%d requests=%d tokens=%d summaries=%d pruned=%d ms=%d\n", s.report.Strategy, n, s.report.Repeats, r.ID, r.Status, r.ErrorType, r.Status == "completed" && !failedCheck(r.Checks), r.Turns, r.Commands, r.RequestCount, r.Usage.Total, r.Compactions, r.Pruned, r.DurationMillis)
	if s.report.Live && (r.ErrorType == string(model.ErrorAuthentication) || r.ErrorType == string(model.ErrorQuota) || r.RequestCount == 0 || !r.Measured) {
		return errors.New("live run stopped: unavailable provider or unverifiable usage; report retained")
	}
	return nil
}

func (s longSuite) execute(ctx context.Context, path string, resume bool) error {
	runners := []longSuite{s}
	paths := []string{path}
	if s.report.Paired {
		other := s
		other.report.Strategy = "prune"
		runners = append(runners, other)
		paths = append(paths, strings.TrimSuffix(path, ".json")+".candidate.json")
	}
	for i, out := range paths {
		lock, err := filelock.AcquireFileLock(out + ".lock")
		if err != nil {
			return err
		}
		defer lock.Close()
		if err := runners[i].prepareReport(out, resume); err != nil {
			return err
		}
	}
	for n := 1; n <= s.report.Repeats; n++ {
		for index, task := range longScenarios() {
			for j := range runners {
				i := (n - 1 + index + j) % len(runners)
				if err := runners[i].runNext(ctx, paths[i], task, n); err != nil {
					return err
				}
			}
		}
	}
	var errs []error
	for _, runner := range runners {
		errs = append(errs, summarizeReport(runner.report))
	}
	return errors.Join(errs...)
}
