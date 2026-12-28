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
