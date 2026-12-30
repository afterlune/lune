package settings

import (
	"errors"
	"github.com/afterlune/lune/app/extensions/subagent"
	core "github.com/afterlune/lune/app/internal/host"
	"runtime"
	"testing"
)

func TestLastSessionSettingsRoundTripPerWorkspace(t *testing.T) {
	store, err := Open(t.TempDir() + "/settings.db")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	first := LastSessionSettings{ModelProfile: "chatgpt:acct:gpt-6", ReasoningEffort: "low", FastProfile: "chatgpt:acct:gpt-6"}
	if err := seedDefaults(store, "/work/one", first); err != nil {
		t.Fatal(err)
	}
	second := LastSessionSettings{ModelProfile: "deepseek:flash", ReasoningEffort: "max"}
	if err := seedDefaults(store, "/work/two", second); err != nil {
		t.Fatal(err)
	}

	loaded, err := store.LastSessionSettings("/work/one")
	if err != nil {
		t.Fatal(err)
	}
	if loaded != first {
		t.Fatalf("workspace one = %+v, want %+v", loaded, first)
	}
	loaded, err = store.LastSessionSettings("/WORK/ONE")
	if err != nil {
		t.Fatal(err)
	}
	if (loaded == first) != (runtime.GOOS == "windows") {
		t.Fatal("workspace identity does not respect platform case rules")
	}
	loaded, err = store.LastSessionSettings("/work/two")
	if err != nil {
		t.Fatal(err)
	}
	if loaded != second {
		t.Fatalf("workspace two = %+v, want %+v", loaded, second)
	}
}

func TestLastSessionSettingsDefaultsToZeroValues(t *testing.T) {
	store, err := Open(t.TempDir() + "/settings.db")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	loaded, err := store.LastSessionSettings("/work/unknown")
	if err != nil {
		t.Fatal(err)
	}
	if loaded != (LastSessionSettings{}) {
		t.Fatalf("unknown workspace = %+v, want zero values", loaded)
	}
}

func TestModelChoicePreservesRoleDefaultsAndScopesFastMode(t *testing.T) {
	store, err := Open(t.TempDir() + "/settings.db")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	last := LastSessionSettings{ModelProfile: "original", ReasoningEffort: "high", FastProfile: "original"}
	last.Orchestrator.Planning.Profile = "planning"
	if err := seedDefaults(store, "/work", last); err != nil {
		t.Fatal(err)
	}
	prefs, _ := store.WorkspaceDefaults("/work", false)
	for _, profile := range []string{"original", "another"} {
		if err := prefs.SelectModel(profile); err != nil {
			t.Fatal(err)
		}
		got, err := store.LastSessionSettings("/work")
		if err != nil || got.ModelProfile != profile || got.ReasoningEffort != "high" || (got.FastProfile != "") != (profile == "original") || got.Orchestrator != last.Orchestrator {
			t.Fatal(got, err)
		}
	}
}

func TestModelChoicePrefersExactProfileOverSharedModelName(t *testing.T) {
	profiles := []core.ModelOption{
		{Profile: "original", Provider: "a", Model: "shared"},
		{Profile: "Shared", Provider: "b", Model: "shared"},
		{Profile: "shared", Provider: "c", Model: "shared"},
	}
	if got, found := FindModelChoice(profiles, "shared"); !found || got.Provider != "c" {
		t.Fatal(got, found)
	}
	if _, found := FindProfile(profiles[:1], "shared"); found {
		t.Fatal("resolved a missing profile by model name")
	}
}

func TestExplicitModelChoiceDisablesRolesAndRetainsAuto(t *testing.T) {
	s, err := Open(t.TempDir() + "/settings.db")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ws := t.TempDir()
	last := LastSessionSettings{ModelProfile: "A", ReasoningEffort: "low", FastProfile: "A"}
	last.Orchestrator.Enabled = true
	last.Orchestrator.Planning.Profile = "A"
	last.Orchestrator.Execution.Profile = "A"
	last.Orchestrator.Subagent.Profile = "A"
	if err = seedDefaults(s, ws, last); err != nil {
		t.Fatal(err)
	}
	prefs, _ := s.WorkspaceDefaults(ws, false)
	if err = prefs.SetEffort(""); err != nil {
		t.Fatal(err)
	}
	if err = prefs.SelectModel("B"); err != nil {
		t.Fatal(err)
	}
	saved, err := s.LastSessionSettings(ws)
	if err != nil {
		t.Fatal(err)
	}
	got, notice := ResolveDraft(saved, []core.ModelOption{{Profile: "A"}, {Profile: "B"}}, "")
	if got.Orchestrator.Enabled || got.Orchestrator.Execution.Profile != "A" || got.FastProfile != "" || got.ModelProfile != "B" || notice != "" {
		t.Errorf("stale role override after explicit model selection: %+v", got)
	}
	if got.ReasoningEffort != "" {
		t.Errorf("explicit Auto became %q", got.ReasoningEffort)
	}
	got, _ = ResolveDraft(LastSessionSettings{}, nil, "")
	if got.ReasoningEffort != DefaultReasoningEffort {
		t.Fatal("lost initial default")
	}
}
func TestDraftWithDeletedRole(t *testing.T) {
	last := LastSessionSettings{ModelProfile: "main"}
	last.Orchestrator.Enabled = true
	last.Orchestrator.Planning.Profile = "main"
	last.Orchestrator.Execution.Profile = "main"
	last.Orchestrator.Subagent.Profile = "gone"
	got, notice := ResolveDraft(last, []core.ModelOption{{Profile: "main"}}, "")
	if got.Orchestrator.Enabled || got.ModelProfile != "main" || got.Orchestrator.Subagent.Profile != "gone" || notice == "" {
		t.Fatal("missing role silently accepted or preset lost")
	}
}

func TestEffortOnlyKeepsCurrentRoleAndProfile(t *testing.T) {
	store, err := Open(t.TempDir() + "/settings.db")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ws := t.TempDir()
	last := LastSessionSettings{ModelProfile: "a", ReasoningEffort: "max", FastProfile: "a"}
	last.Orchestrator.Enabled = true
	last.Orchestrator.Planning.Profile = "a"
	last.Orchestrator.Execution.Profile = "b"
	last.Orchestrator.Subagent.Profile = "a"
	if err := seedDefaults(store, ws, last); err != nil {
		t.Fatal(err)
	}
	prefs, _ := store.WorkspaceDefaults(ws, false)
	if err := prefs.SetEffort("low"); err != nil {
		t.Fatal(err)
	}
	got, err := store.LastSessionSettings(ws)
	if err != nil {
		t.Fatal(err)
	}
	last.ReasoningEffort = "low"
	if got != last {
		t.Fatal("effort replaced the selected profile or roles")
	}
	draft, note := ResolveDraft(got, []core.ModelOption{{Profile: "a", SupportsFastMode: true}, {Profile: "b"}}, "")
	if note != "" || draft != last {
		t.Fatal("valid draft dropped a role or preference")
	}
}

func seedDefaults(s *Store, workspace string, v LastSessionSettings) error {
	p, err := s.WorkspaceDefaults(workspace, false)
	if err != nil {
		return err
	}
	if err = p.SelectModel(v.ModelProfile); err != nil {
		return err
	}
	if err = p.SetEffort(v.ReasoningEffort); err != nil {
		return err
	}
	if err = p.SetFast(v.ModelProfile, "", v.FastProfile != ""); err != nil {
		return err
	}
	return p.SetRoles(subagent.OrchestratorSettings{}, v.Orchestrator)
}

func TestWorkspaceChoiceInterleaving(t *testing.T) {
	path, ws := t.TempDir()+"/prefs.db", t.TempDir()
	open := func() WorkspaceDefaults {
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		p, err := s.WorkspaceDefaults(ws, false)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	a, b := open(), open()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(a.SetFast("a", "a", true))
	raw, err := b.Load()
	check(err)
	if raw.ModelProfile != "" || raw.FastProfile != "a" {
		t.Fatal("Fast pinned project model")
	}
	check(b.SelectModel("b"))
	check(a.SetEffort(""))
	if err := a.SetFast("a", "a", true); !errors.Is(err, ErrPreferenceConflict) {
		t.Fatal("stale Fast", err)
	}
	check(b.SetFast("b", "a", true))
	next := raw.Orchestrator
	next.Planning.Profile = "p"
	check(b.SetRoles(raw.Orchestrator, next))
	if err := a.SetRoles(raw.Orchestrator, raw.Orchestrator); !errors.Is(err, ErrPreferenceConflict) {
		t.Fatal("stale roles", err)
	}
	got, err := a.Load()
	check(err)
	if got.FastProfile != "b" || got.ModelProfile != "b" || got.ReasoningEffort != "auto" || got.Orchestrator != next {
		t.Fatal(got)
	}
}

func TestRememberSessionPersistsBudgetAndExcludesPermissions(t *testing.T) {
	store, err := Open(t.TempDir() + "/settings.db")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ws := t.TempDir()
	prefs, err := store.WorkspaceDefaults(ws, false)
	if err != nil {
		t.Fatal(err)
	}
	ctxWin, maxOut, reserve := int64(512_000), int64(32_000), int64(8_000)
	autoOn := true
	threshold := 0.72
	saved := core.SessionSettings{
		ModelProfile:         "gpt-pro",
		ReasoningEffort:      "high",
		FastMode:             true,
		PermissionMode:       string(core.PermissionFullAccess),
		ContextWindow:        &ctxWin,
		MaxOutputTokens:      &maxOut,
		ReserveOutputTokens:  &reserve,
		AutoCompact:          &autoOn,
		AutoCompactThreshold: &threshold,
	}
	if err := prefs.RememberSession(saved); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.LastSessionSettings(ws)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.ModelProfile != "gpt-pro" || loaded.ReasoningEffort != "high" || loaded.FastProfile != "gpt-pro" {
		t.Fatalf("unexpected model defaults: %+v", loaded)
	}
	if loaded.ContextWindow == nil || *loaded.ContextWindow != 512_000 ||
		loaded.MaxOutputTokens == nil || *loaded.MaxOutputTokens != 32_000 ||
		loaded.ReserveOutputTokens == nil || *loaded.ReserveOutputTokens != 8_000 ||
		loaded.AutoCompact == nil || !*loaded.AutoCompact ||
		loaded.AutoCompactThreshold == nil || *loaded.AutoCompactThreshold != 0.72 {
		t.Fatalf("unexpected budget defaults: %+v", loaded)
	}
	draft, err := loaded.Draft()
	if err != nil {
		t.Fatal(err)
	}
	if draft.PermissionMode != "" {
		t.Fatalf("RememberSession must never inherit permissions, got %q", draft.PermissionMode)
	}
	if draft.ContextWindow == nil || *draft.ContextWindow != 512_000 || draft.MaxOutputTokens == nil || *draft.MaxOutputTokens != 32_000 {
		t.Fatalf("Draft lost budget fields: %+v", draft)
	}
	// If the remembered model disappears, model-specific window/output overrides reset.
	resolved, notice := ResolveDraft(loaded, []core.ModelOption{{Profile: "fallback"}}, "fallback")
	if notice == "" || resolved.ContextWindow != nil || resolved.MaxOutputTokens != nil || resolved.AutoCompactThreshold == nil {
		t.Fatalf("unexpected fallback resolution: %+v notice=%q", resolved, notice)
	}
}

func TestRememberSessionPreservesWorkspaceOrchestratorPresets(t *testing.T) {
	store, err := Open(t.TempDir() + "/settings.db")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ws := t.TempDir()
	prefs, err := store.WorkspaceDefaults(ws, false)
	if err != nil {
		t.Fatal(err)
	}
	ctxPlan, ctxExec := int64(256_000), int64(2_000_000)
	roles := subagent.OrchestratorSettings{
		Enabled:     true,
		Planning:    subagent.RoleModel{Profile: "plan", Effort: "high", ContextWindow: &ctxPlan},
		Execution:   subagent.RoleModel{Profile: "work", Effort: "medium", ContextWindow: &ctxExec},
		Subagent:    subagent.RoleModel{Profile: "work", Effort: "low"},
		AutoExecute: true,
	}
	if err := prefs.SetRoles(subagent.OrchestratorSettings{}, roles); err != nil {
		t.Fatal(err)
	}

	// Opening a single-model session must clear Enabled without losing role presets.
	singleWindow := int64(1_000_000)
	if err := prefs.RememberSession(core.SessionSettings{ModelProfile: "work", ContextWindow: &singleWindow}); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.LastSessionSettings(ws)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Orchestrator.Enabled {
		t.Fatalf("expected Enabled=false after RememberSession on single-model session, got %+v", loaded.Orchestrator)
	}
	if !loaded.Orchestrator.AutoExecute ||
		loaded.Orchestrator.Planning.Profile != "plan" ||
		loaded.Orchestrator.Planning.ContextWindow == nil || *loaded.Orchestrator.Planning.ContextWindow != ctxPlan ||
		loaded.Orchestrator.Execution.Profile != "work" ||
		loaded.Orchestrator.Execution.ContextWindow == nil || *loaded.Orchestrator.Execution.ContextWindow != ctxExec ||
		loaded.Orchestrator.Subagent.Profile != "work" {
		t.Fatalf("RememberSession discarded saved orchestrator presets: %+v", loaded.Orchestrator)
	}

	// Optimistic concurrency guard must succeed when saving updated roles against loaded.Orchestrator.
	updated := loaded.Orchestrator
	updated.Enabled = true
	updated.AutoExecute = false
	if err := prefs.SetRoles(loaded.Orchestrator, updated); err != nil {
		t.Fatalf("SetRoles failed after RememberSession json_remove: %v", err)
	}
}
