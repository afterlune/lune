package settings

import "testing"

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
	if loaded != first {
		t.Fatalf("workspace lookup is case sensitive: %+v", loaded)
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
