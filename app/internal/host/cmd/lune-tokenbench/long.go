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
	"slices"
	"strings"
	"time"

	modeladapters "github.com/afterlune/lune/app/adapters/model"
	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	"github.com/afterlune/lune/app/internal/filelock"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/ext"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/tools"
)

const (
	reportVersion   = 5
	caseBudget      = 100_000
	caseTimeout     = 10 * time.Minute
	pressureWindow  = int64(16384)
	pressureReserve = int64(2048)
	// A single audit reread can otherwise occupy every remaining request
	// without crossing the context threshold before the case budget runs out.
	pressureThreshold = 0.4
)

type longOptions struct {
	config, profile, helper, scenario, oauthHelper string
	repeat                                         int
	live, paired, pruneFirst                       bool
}

type longSuite struct {
	oauthHelper string
	login       loginInfo
	runner      string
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

// API-key runs use only the named route in the supplied file. Never
// consult shared settings, a keyring, or another provider's environment.
func benchmarkProject(path, name string) (core.ProjectConfig, error) {
	p := core.DefaultProjectConfig()
	b, err := os.ReadFile(path)
	if err != nil {
		return p, err
	}
	var in struct {
		Runtime core.RuntimeConfig
		Models  struct {
			DefaultProfile string
			Profiles       map[string]model.ModelProfile
			Providers      map[string]json.RawMessage
		}
	}
	in.Runtime = p.Runtime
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
	var selected struct {
		model.ProviderConfig
		APIKeyEnv, APIKeyEncrypted, APIKeyKeyringRef json.RawMessage
	}
	if json.Unmarshal(in.Models.Providers[m.Provider], &selected) != nil {
		return p, errors.New("invalid or missing benchmark provider")
	}
	if selected.APIKeyEncrypted != nil || selected.APIKeyKeyringRef != nil {
		return p, errors.New("isolated benchmarks require an explicit apiKey or apiKeyEnv instead of a saved login")
	}
	if selected.APIKeyEnv != nil {
		var env string
		if json.Unmarshal(selected.APIKeyEnv, &env) != nil || env == "" || env != strings.TrimSpace(env) || selected.APIKey != "" {
			return p, errors.New("invalid or conflicting benchmark credential sources")
		}
		selected.APIKey = os.Getenv(env)
		if strings.TrimSpace(selected.APIKey) == "" {
			return p, errors.New("missing benchmark environment credential")
		}
	}
	p.Models.DefaultProfile = name
	p.Models.Profiles[name] = m
	p.Models.Providers[m.Provider] = selected.ProviderConfig
	p.Runtime.ContextWindow = in.Runtime.ContextWindow
	p.Runtime.AutoCompact = in.Runtime.AutoCompact
	p.Runtime.AutoCompactThreshold = in.Runtime.AutoCompactThreshold
	p.Runtime.ReserveOutputTokens = in.Runtime.ReserveOutputTokens
	return p, p.Validate()
}

func selectedScenarios(id string) ([]scenario, error) {
	if id == "overview" {
		return []scenario{overviewScenario()}, nil
	}
	tasks := longScenarios()
	if id == "assessment" {
		for _, s := range tasks {
			if s.ID == "durations" {
				return []scenario{overviewScenario(), retentionScenario(false), retentionScenario(true), s}, nil
			}
		}
		return nil, errors.New("missing repair scenario")
	}
	if id == "" {
		return tasks, nil
	}
	for _, task := range tasks {
		if task.ID == id {
			return []scenario{task}, nil
		}
	}
	return nil, errors.New("unknown long scenario")
}

func newLongSuite(ctx context.Context, opts longOptions) (longSuite, error) {
	tasks, err := selectedScenarios(opts.scenario)
	if err != nil {
		return longSuite{}, err
	}
	live, profile := opts.live, opts.profile
	var info loginInfo
	project := core.DefaultProjectConfig()
	if opts.oauthHelper != "" {
		p, err := startLogin(ctx, opts.oauthHelper)
		if err != nil {
			return longSuite{}, err
		}
		info = p.info
		if err := p.close(); err != nil {
			return longSuite{}, err
		}
		project.Models.DefaultProfile = "chatgpt"
		project.Models.Providers["chatgpt"] = model.ProviderConfig{Protocol: "terminal-account-responses"}
		project.Models.Profiles["chatgpt"] = model.ModelProfile{Provider: "chatgpt", Model: info.Model, ContextWindow: info.Window, MaxOutputTokens: info.Output}
	} else if live {
		var err error
		project, err = benchmarkProject(opts.config, profile)
		if err != nil {
			return longSuite{}, err
		}
		m := project.Models.Profiles[project.Models.DefaultProfile]
		if strings.TrimSpace(project.Models.Providers[m.Provider].APIKey) == "" {
			return longSuite{}, errors.New("the selected provider has no configured credential")
		}
	} else {
		project.Models.Providers["offline"] = model.ProviderConfig{Protocol: model.ProtocolResponses}
		project.Models.Profiles["offline"] = model.ModelProfile{Provider: "offline", Model: "script", ContextWindow: 1000000}
		project.Models.DefaultProfile = "offline"
	}
	lab, err := checkRuntime(ctx, opts.helper)
	if err != nil {
		return longSuite{}, err
	}
	profile = project.Models.DefaultProfile
	m := project.Models.Profiles[profile]
	p := project.Models.Providers[m.Provider]
	if (opts.scenario == "overview" || opts.scenario == "assessment") && (p.ServerCompaction || m.ContextWindow > 0 && m.ContextWindow < 24576) {
		return longSuite{}, errors.New("overview requires local compaction and a 24576 token window")
	}
	if slices.ContainsFunc(tasks, scenario.pressure) && (p.ServerCompaction || m.ContextWindow > 0 && m.ContextWindow < pressureWindow) {
		return longSuite{}, errors.New("pressure trials require local compaction and a sufficient model window")
	}
	report := benchmarkReport{Scenario: opts.scenario, PruneFirst: opts.pruneFirst, Paired: opts.paired, Version: reportVersion, Suite: "long", Strategy: "baseline", Live: live, Repeats: opts.repeat, Profile: profile, Provider: m.Provider, Protocol: p.Protocol, Model: m.Model, TokenBudget: caseBudget, TimeoutSeconds: int64(caseTimeout / time.Second), CreatedAt: time.Now().UTC()}
	if !live {
		report.Protocol = "replay"
	}
	report.Contract = fingerprint([]any{tasks, project.Runtime, m, p.Protocol, p.BaseURL, p.ServerCompaction, pressureWindow, pressureReserve, pressureThreshold, caseBudget, caseTimeout, verificationReminder, reservationMargin})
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
	runner := fmt.Sprintf("%x", digest.Sum(nil))
	build := runner
	if opts.oauthHelper != "" {
		helper, err := os.Open(opts.oauthHelper)
		if err != nil {
			return longSuite{}, err
		}
		defer helper.Close()
		if _, err := io.Copy(digest, helper); err != nil {
			return longSuite{}, err
		}
		runner = fmt.Sprintf("%x", digest.Sum(nil))
	}
	if opts.scenario == "overview" || opts.scenario == "assessment" {
		runner = build
	}
	if report.Scenario != "" || opts.oauthHelper != "" {
		// Never pool runs from different logins or native helper builds.
		report.Contract = fingerprint([]any{report.Contract, runner, info.Binding, opts.pruneFirst})
	}
	return longSuite{labRuntime: lab, project: project, report: report, runner: runner, oauthHelper: opts.oauthHelper, login: info}, nil
}

type labHost struct {
	*core.Core
	db    *sqlite.Store
	set   *tools.Toolset
	login *loginProvider
}

func (h *labHost) close() error {
	if h == nil {
		return nil
	}
	ctx := context.Background()
	err := errors.Join(h.Core.Close(ctx), h.set.Close(ctx), h.db.Close())
	if h.login != nil {
		err = errors.Join(err, h.login.close())
	}
	return err
}

func (s longSuite) open(ctx context.Context, e labExecutor, state string, replay *scenarioReplay, trace *trialTrace) (*labHost, error) {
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
	if replay.scenario.recall() {
		available = nil
	}
	cfg := core.Config{Logger: slog.New(slog.DiscardHandler), Workspace: e.workspace, StateDir: state, ProjectConfig: &s.project, Tools: available,
		SessionStore: db.Session(), LeaseGuard: db, PermissionCeiling: core.PermissionWorkspace, PermissionPolicy: set.PermissionPolicy(nil), ProtocolAdapters: modeladapters.Adapters()}
	pressure := replay.scenario.pressure() && !replay.scenario.questions()
	if s.report.Paired || s.report.Scenario != "" || pressure {
		compactor := trialCompactor{pressure: pressure}
		if s.report.Strategy == "prune" {
			compactor.sources = replay.scenario.Files
		}
		cfg.ContextCompactor = compactor
	}
	var login *loginProvider
	if s.oauthHelper != "" {
		login, err = startLogin(ctx, s.oauthHelper)
		if err == nil && login.info != s.login {
			err = errors.New("ChatGPT identity changed during benchmark")
		}
		if err != nil {
			if login != nil {
				_ = login.close()
			}
			_ = set.Close(ctx)
			_ = db.Close()
			return nil, err
		}
		cfg.ModelProviders = map[string]model.Provider{login.Name(): login}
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
	if trace != nil {
		trace.attach(&cfg, s.report.Provider)
	}
	proof := &verificationHook{workspace: e.workspace, tests: e.tests, trace: trace}
	if e.tests != nil && !replay.scenario.questions() {
		cfg.BeforeFinalizeHooks = []ext.BeforeFinalizeHook{proof}
	}
	client, err = core.New(cfg)
	if err != nil {
		if login != nil {
			_ = login.close()
		}
		_ = set.Close(ctx)
		_ = db.Close()
		return nil, err
	}
	proof.client = client
	return &labHost{Core: client, db: db, set: set, login: login}, nil
}

func (s longSuite) settings(task scenario) core.SessionSettings {
	settings := core.SessionSettings{ModelProfile: s.report.Profile, PermissionMode: string(core.PermissionWorkspace), ReasoningEffort: s.report.Reasoning}
	if task.pressure() && s.report.Scenario != "assessment" {
		window, reserve, ratio, auto := pressureWindow, pressureReserve, pressureThreshold, true
		settings.ContextWindow, settings.ReserveOutputTokens, settings.AutoCompactThreshold, settings.AutoCompact = &window, &reserve, &ratio, &auto
	}
	if task.ID == "overview" || s.report.Scenario == "assessment" {
		settings.ContextWindow = new(int64(24576))
		settings.ReserveOutputTokens = new(int64(2048))
		settings.AutoCompact = new(task.ID != "recall")
		settings.AutoCompactThreshold = new(0.4)
		if task.ID == "retention" {
			settings.AutoCompactThreshold = new(0.15)
		}
	}
	return settings
}

func (s longSuite) run(parent context.Context, task scenario, n int, admit func() error) (c caseReport, runErr error) {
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
	if task.ID == "overview" {
		if err := initOverview(ctx, e.workspace); err != nil {
			return c, err
		}
	}
	e.tests = newTestRuns(task)
	if s.report.Scenario == "assessment" && task.ID == "durations" {
		e.tests.initial = e.tests.revision(e.workspace)
	}
	state := filepath.Join(dir, "state")
	replay := &scenarioReplay{scenario: task}
	if !s.report.Live && s.report.Paired {
		replay.meter = new(replayMeter)
		defer func() { c.ReplayContext = replay.meter.rows }()
	}
	var trace *trialTrace
	if s.report.Scenario != "" || s.report.Paired || s.report.Live {
		trace = &trialTrace{live: s.report.Live, overview: task.ID == "overview", recall: task.recall()}
	}
	host, err := s.open(ctx, e, state, replay, trace)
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
	// Initial setup can fail without sending a request. Reserve the attempt
	// only once the host is ready, before any turn or summary can run.
	if err := admit(); err != nil {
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
			err = host.close()
			host = nil
			if err != nil {
				return c, err
			}
			host, err = s.open(ctx, e, state, replay, trace)
			if err != nil {
				return c, err
			}
			c.Restarted = true
		}
		if trace != nil {
			c.Diagnostics = append(c.Diagnostics, turnEvidence{Turn: index + 1, Reopened: index == 1 && task.Restart})
			trace.begin(&c.Diagnostics[index], step.Task)
		}
		result, turnErr := host.RunTask(ctx, core.TaskRequest{SessionID: session.ID, Input: input, NoInteractiveDecisions: true,
			Execution: core.ExecutionOptions{TokenBudget: limit, ModelMaxAttempts: 1}})
		elapsed := time.Since(start).Milliseconds()
		c.DurationMillis += elapsed
		if trace != nil {
			trace.finish(elapsed, result.Status)
		}
		c.Turns++
		turns[result.ExecutionID] = index + 1
		journal, err := readJournal(context.Background(), state)
		if err != nil {
			return c, err
		}
		if err := c.observeJournal(journal, turns); err != nil {
			return c, err
		}
		if trace != nil {
			for i, r := range journal.Requests {
				if prefix, ok := trace.prefixes[r.RequestID]; ok {
					c.Attempts[i].Prefix = prefix
				}
			}
			if result.Status == core.TaskCompleted {
				stored, getErr := host.GetSession(ctx, session.ID)
				if getErr != nil {
					return c, getErr
				}
				if err := trace.observeTranscript(stored, result.ExecutionID); err != nil {
					return c, err
				}
			}
		}
		if turnErr != nil || result.Status != core.TaskCompleted || trace != nil && trace.blocked != nil {
			c.ErrorType = "turn_failed"
			if result.ModelFailure != nil {
				c.ErrorType = string(result.ModelFailure.Category)
				c.HTTPStatus = result.ModelFailure.StatusCode
			}
			if trace != nil && trace.blocked != nil {
				c.HTTPStatus = trace.blocked.StatusCode
				c.ErrorType = string(trace.blocked.Category)
				switch trace.blocked.Code {
				case "unverified_usage":
					c.ErrorType = "unverified_or_exhausted_budget"
				case "max_output_tokens", "incomplete_response":
					c.ErrorType = trace.blocked.Code
				}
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
		if task.questions() {
			intact := task.recall() || overviewIntact(e.workspace, task)
			trace.scoreQuestion(&c, task, index, finalText(result.Response), intact)
			if !intact {
				c.ErrorType = "fixture_changed"
				break
			}
			continue
		}
		if replay.meter != nil && task.pressure() {
			saved, err := host.GetSession(ctx, session.ID)
			if err != nil {
				return c, err
			}
			if !retainedReads(task.History, saved.History) {
				return c, errors.New("original tool results missing from stored transcript")
			}
		}
		files, valid := submission(e.workspace, task)
		if valid {
			e.tests.submitted[result.ExecutionID] = fingerprint(files)
		}
		checks, err := s.verifySubmission(ctx, task, index, files, valid)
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
	if err := collectEvents(context.Background(), host.Core, session.ID, &c, turns, e.tests); err != nil {
		return c, err
	}
	if c.ErrorType == "" {
		c.Status = "completed"
	}
	if s.report.Scenario == "assessment" {
		finishAssessment(&c, task)
	}
	if task.questions() {
		return c, nil
	}
	c.Checks = append(c.Checks, checkResult{Description: commandCheck, Passed: c.Turns == len(task.Turns) && c.VerifiedTurns == c.Turns})
	if task.pressure() {
		c.Checks = append(c.Checks, checkResult{Description: "exercised assigned compaction strategy", Passed: c.Compactions > 0 && (c.Pruned > 0) == (s.report.Strategy == "prune")})
	}
	return c, nil
}

func (s *longSuite) prepareReport(path string, resume bool) error {
	prev, err := readReport(path)
	if os.IsNotExist(err) && !resume {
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
	cases, err := selectedScenarios(s.report.Scenario)
	if err != nil {
		return err
	}
	if len(prev.Cases) > len(cases)*s.report.Repeats {
		return errors.New("long report has extra attempts")
	}
	for i, run := range prev.Cases {
		want := cases[i%len(cases)]
		if run.ID != want.ID || run.Repeat != 1+i/len(cases) || run.Contract != fingerprint(want) {
			return errors.New("long report has a missing or inconsistent run")
		}
	}
	if s.report.Live {
		for _, c := range prev.Cases {
			if c.stopLive() {
				return errors.New("resume blocked by unconfirmed or exhausted live attempt")
			}
		}
	}
	s.report = prev
	return nil
}

func (r caseReport) stopLive() bool {
	switch r.ErrorType {
	case string(model.ErrorAuthentication), string(model.ErrorQuota), string(model.ErrorRateLimit), "unverified_or_exhausted_budget":
		return true
	}
	return r.Status == "interrupted" || r.RequestCount == 0 || !r.Measured || r.Usage.Measured != r.RequestCount ||
		r.Usage.Unconfirmed != 0 || r.Usage.Total <= 0 || r.Usage.Total >= caseBudget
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
	index := len(s.report.Cases)
	r, err := s.run(ctx, task, n, func() error {
		pending := s.report
		pending.Cases = append(pending.Cases, caseReport{ID: task.ID, Repeat: n, Contract: fingerprint(task), Status: "interrupted"})
		if err := saveReport(path, pending); err != nil {
			return err
		}
		s.report = pending
		return nil
	})
	if err != nil {
		if len(s.report.Cases) == index {
			return err
		}
		// An admitted attempt may have been billed. Keep any settled
		// turns but never dispatch this attempt again.
		r.Status = "interrupted"
	}
	s.report.Cases[index] = r
	if saveErr := saveReport(path, s.report); err != nil || saveErr != nil {
		return errors.Join(err, saveErr)
	}
	total := "unknown"
	if r.Measured {
		total = fmt.Sprint(r.Usage.Total)
	}
	fmt.Printf("%s %d/%d %s status=%s failure=%s passed=%t turns=%d commands=%d requests=%d tokens=%s summaries=%d pruned=%d ms=%d\n", s.report.Strategy, n, s.report.Repeats, r.ID, r.Status, r.ErrorType, r.passed(), r.Turns, r.Commands, r.RequestCount, total, r.PurposeUsage[string(core.UsagePurposeCompaction)].Requests, r.Pruned, r.DurationMillis)
	if s.report.Live && r.stopLive() {
		return errors.New("live run stopped: unavailable provider or unverifiable usage; report retained")
	}
	return nil
}

// The two files are projections of one alternating execution. A missing
// earlier slot is not evidence that it is safe to run it again.
func checkPairPrefix(base, candidate benchmarkReport, scenarios int) error {
	if base.CreatedAt.IsZero() || !base.CreatedAt.Equal(candidate.CreatedAt) {
		return errors.New("paired reports must originate from the same run")
	}
	n, m := len(base.Cases), len(candidate.Cases)
	if n == m {
		return nil
	}
	pos := min(n, m)
	pruneFirst := firstStrategy(pos/scenarios+1, pos%scenarios, base.PruneFirst) == 1
	if n == m+1 && !pruneFirst || m == n+1 && pruneFirst {
		return nil
	}
	return errors.New("paired reports do not form a contiguous execution prefix")
}

func firstStrategy(repeat, index int, pruneFirst bool) int {
	offset := 0
	if pruneFirst {
		offset = 1
	}
	return (repeat - 1 + index + offset) % 2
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
	cases, err := selectedScenarios(s.report.Scenario)
	if err != nil {
		return err
	}
	if resume && len(runners) == 2 {
		if err := checkPairPrefix(runners[0].report, runners[1].report, len(cases)); err != nil {
			return err
		}
	}
	// Persist the contract (scenario set, strategy, order, repetitions and
	// budget) for both arms before any task is admitted.
	if !resume {
		for i, path := range paths {
			if err := saveReport(path, runners[i].report); err != nil {
				return err
			}
		}
	}
	for n := 1; n <= s.report.Repeats; n++ {
		for index, task := range cases {
			for j := range runners {
				i := (firstStrategy(n, index, s.report.PruneFirst) + j) % len(runners)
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
