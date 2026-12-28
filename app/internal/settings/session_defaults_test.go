package settings

import (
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

	first := LastSessionSettings{ModelProfile: "chatgpt:acct:gpt-6", ReasoningEffort: "low", FastMode: true}
	if err := store.SaveLastSessionSettings("/work/one", first); err != nil {
		t.Fatal(err)
	}
	second := LastSessionSettings{ModelProfile: "deepseek:flash", ReasoningEffort: "max"}
	if err := store.SaveLastSessionSettings("/work/two", second); err != nil {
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
	last := LastSessionSettings{ModelProfile: "original", ReasoningEffort: "high", FastMode: true}
	last.Orchestrator.Planning.Profile = "planning"
	if err := store.SaveLastSessionSettings("/work", last); err != nil {
		t.Fatal(err)
	}
	for _, profile := range []string{"original", "another"} {
		if err := store.SaveModelChoice("/work", profile, "low"); err != nil {
			t.Fatal(err)
		}
		got, err := store.LastSessionSettings("/work")
		if err != nil || got.ModelProfile != profile || got.ReasoningEffort != "low" || got.FastMode != (profile == "original") || got.Orchestrator != last.Orchestrator {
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
	last := LastSessionSettings{ModelProfile: "A", ReasoningEffort: "low", FastMode: true}
	last.Orchestrator.Enabled = true
	last.Orchestrator.Planning.Profile = "A"
	last.Orchestrator.Execution.Profile = "A"
	last.Orchestrator.Subagent.Profile = "A"
	if err = s.SaveLastSessionSettings(ws, last); err != nil {
		t.Fatal(err)
	}
	if err = s.SaveModelChoice(ws, "B", ""); err != nil {
		t.Fatal(err)
	}
	saved, err := s.LastSessionSettings(ws)
	if err != nil {
		t.Fatal(err)
	}
	got, notice := ResolveDraft(saved, []core.ModelOption{{Profile: "A"}, {Profile: "B"}})
	if got.Orchestrator.Enabled || got.Orchestrator.Execution.Profile != "A" || got.FastMode || got.ModelProfile != "B" || notice != "" {
		t.Errorf("stale role override after explicit model selection: %+v", got)
	}
	if got.ReasoningEffort != "" {
		t.Errorf("explicit Auto became %q", got.ReasoningEffort)
	}
	got, _ = ResolveDraft(LastSessionSettings{}, nil)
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
	got, notice := ResolveDraft(last, []core.ModelOption{{Profile: "main"}})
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
	last := LastSessionSettings{ModelProfile: "a", ReasoningEffort: "max", FastMode: true}
	last.Orchestrator.Enabled = true
	last.Orchestrator.Planning.Profile = "a"
	last.Orchestrator.Execution.Profile = "b"
	last.Orchestrator.Subagent.Profile = "a"
	if err := store.SaveLastSessionSettings(ws, last); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveModelChoice(ws, "", "low"); err != nil {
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
	draft, note := ResolveDraft(got, []core.ModelOption{{Profile: "a", SupportsFastMode: true}, {Profile: "b"}})
	if note != "" || draft != last {
		t.Fatal("valid draft dropped a role or preference")
	}
}
