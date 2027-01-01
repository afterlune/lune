package app

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/afterlune/lune/app/internal/modelauth"
	"github.com/afterlune/lune/app/internal/settings"
)

func TestModelSourceAcrossEntrypoints(t *testing.T) {
	key, other, privatePath := rand.Text(), rand.Text(), rand.Text()
	var lists, turns atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key {
			t.Error("request used a different identity")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/" + privatePath + "/models":
			lists.Add(1)
			fmt.Fprint(w, `{"data":[{"id":"fixture"}]}`)
		case "/" + privatePath + "/responses":
			var req struct{ Model string }
			if json.NewDecoder(r.Body).Decode(&req) != nil || req.Model != "fixture" {
				t.Error("wrong model")
			}
			turns.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: "+`{"type":"response.completed","response":{"id":"done","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"identity verified"}]}],"usage":{"input_tokens":20,"output_tokens":5}}}`+"\n\ndata: [DONE]\n\n")
		default:
			t.Error("request used an unexpected path")
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	ws := t.TempDir()
	doc := func(credential string) map[string]any {
		return map[string]any{"models": map[string]any{
			"providers": map[string]any{"endpoint": map[string]any{"protocol": "responses", "baseURL": server.URL + "/" + privatePath, "apiKey": credential}},
			"profiles":  map[string]any{"main": map[string]any{"provider": "endpoint", "model": "fixture"}}, "defaultProfile": "main",
		}, "runtime": map[string]any{}}
	}
	raw, err := json.Marshal(doc(other))
	if err != nil {
		t.Fatal(err)
	}
	writeUserProjectConfigForTest(t, string(raw))
	// Seed the temporary settings database without writing to the OS keyring.
	path, err := settings.UserSettingsPath()
	if err != nil {
		t.Fatal(err)
	}
	store, err := settings.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	inspect := func(profileSource, providerSource, credential string) {
		t.Helper()
		var out bytes.Buffer
		if err := RunWithStreams([]string{"--model-source", "-C", ws, "-m", "main"}, nil, &out, &out); err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{key, other, privatePath} {
			if strings.Contains(out.String(), secret) {
				t.Fatal("source diagnostic exposed private data")
			}
		}
		var info map[string]string
		if json.Unmarshal(out.Bytes(), &info) != nil || info["model"] != "fixture" || info["profileSource"] != profileSource || info["providerSource"] != providerSource || info["credentialSource"] != credential || info["origin"] != server.URL {
			t.Fatal("source does not reflect selected model")
		}
	}
	inspect("config.json", "config.json", "config.json")
	dir, err := settings.UserSettingsDirectory()
	if err != nil {
		t.Fatal(err)
	}
	if saved, err := os.ReadFile(filepath.Join(dir, "config.json")); err != nil || !bytes.Equal(saved, raw) {
		t.Fatal("inspection rewrote credentials")
	}
	if err := store.SaveWebConfig("", testConfigRevision(t, store, ""), doc(other), ""); err != nil {
		t.Fatal(err)
	}
	inspect("shared", "shared", "settings")
	override := doc(key)
	models := override["models"].(map[string]any)
	delete(models, "profiles")
	delete(models, "defaultProfile")
	if err := store.SaveWebConfig(ws, testConfigRevision(t, store, ws), override, ""); err != nil {
		t.Fatal(err)
	}
	inspect("shared", "workspace", "settings")
	if turns.Load()+lists.Load() != 0 {
		t.Fatal("diagnostic contacted the provider")
	}
	if _, err := store.TestWebProvider(t.Context(), ws, settings.ProviderTestInput{Provider: "endpoint"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.FetchWebProviderModels(t.Context(), ws, "endpoint"); err != nil {
		t.Fatal(err)
	}
	for _, manager := range []*modelauth.Manager{nil, modelauth.New(store)} {
		web := workspaceHost{store: store, accounts: manager, diagnostics: io.Discard}
		project, ready, err := web.projectFor(ws)
		if err != nil || !ready || project.Models.Providers["endpoint"].APIKey != key {
			t.Fatal("workspace service selected a different credential")
		}
	}
	serverConfig, err := workspaceCoreConfig(store, ws, io.Discard)
	if err != nil || serverConfig.ProjectConfig.Models.Providers["endpoint"].APIKey != key {
		t.Fatal("server selected a different credential")
	}
	var answer bytes.Buffer
	if err := RunWithStreams([]string{"-C", ws, "check identity"}, nil, &answer, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(answer.String(), "identity verified") || turns.Load() != 1 || lists.Load() != 2 {
		t.Fatal("expected two model lists and one inference")
	}
	if err := store.ResetWebWorkspaceConfig(ws, testConfigRevision(t, store, ws)); err != nil {
		t.Fatal(err)
	}
	inspect("shared", "shared", "settings")
}

func TestMissingSharedCredentialDoesNotFallBack(t *testing.T) {
	ws := t.TempDir()
	writeUserProjectConfigForTest(t, `{"models":{"providers":{"test":{"protocol":"responses","baseURL":"https://example.invalid"}},"profiles":{"main":{"provider":"test","model":"other"}},"defaultProfile":"main"},"runtime":{}}`)
	store, err := settings.OpenUser()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const name = "LUNE_TEST_MODEL_SOURCE"
	t.Setenv(name, "")
	doc := map[string]any{"models": map[string]any{"providers": map[string]any{"test": map[string]any{"protocol": "responses", "baseURL": "https://example.invalid", "apiKeyEnv": name}}, "profiles": map[string]any{"main": map[string]any{"provider": "test", "model": "shared"}}, "defaultProfile": "main"}}
	if err := store.SaveWebConfig("", testConfigRevision(t, store, ""), doc, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := workspaceCoreConfig(store, ws, io.Discard); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatal("accepted a missing credential")
	}
	var out bytes.Buffer
	if err := RunWithStreams([]string{"--model-source", "-C", ws}, nil, &out, io.Discard); err != nil || !strings.Contains(out.String(), "missing environment variable") {
		t.Fatal("cannot diagnose missing source")
	}
	t.Setenv(name, rand.Text())
	if _, err := workspaceCoreConfig(store, ws, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := localBase(store, ws, nil, false); err == nil {
		t.Fatal("failed settings read silently used file")
	}
}

func TestModelSourceRejectsExecution(t *testing.T) {
	for _, arg := range []string{"do work", "--cli", "--tui", "--plan", "--session=abc", "--a2a-listen=localhost:7100"} {
		if _, err := ParseFlags([]string{"--model-source", arg}); err == nil {
			t.Fatalf("accepted conflicting argument %q", arg)
		}
	}
}

func TestWorkspaceToolchainGrantsFailClosed(t *testing.T) {
	store, err := settings.Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ws := t.TempDir()
	if err := store.SaveWorkspaceCommandToolchainPaths(ws, []string{}); err != nil {
		t.Fatal(err)
	}
	if roots, err := workspaceToolchainRoots(store, ws); err != nil || len(roots) != 0 {
		t.Fatal("overrode an explicit empty set of grants", err)
	}
	root := filepath.VolumeName(ws) + string(filepath.Separator)
	valid, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, saved := range [][]string{{root}, {root, valid}} {
		if err := store.SaveWorkspaceCommandToolchainPaths(ws, saved); err != nil {
			t.Fatal(err)
		}
		if got, err := workspaceToolchainRoots(store, ws); err != nil || !slices.Equal(got, saved[1:]) {
			t.Fatalf("saved %v, got %v, err=%v", saved, got, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := workspaceToolchainRoots(store, ws); err == nil {
		t.Fatal("failed read changed the set of grants")
	}
}

func TestDraftModelSourceAndCompactionDefaults(t *testing.T) {
	ws := t.TempDir()
	const data = `{"models":{"providers":{"test":{"protocol":"responses","baseURL":"https://example.invalid"}},"profiles":{"main":{"provider":"test","model":"one"},"other":{"provider":"test","model":"two"}},"defaultProfile":"main"},"runtime":{}}`
	writeUserProjectConfigForTest(t, data)
	store, err := settings.OpenUser()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	f, err := localBase(store, ws, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(data), &doc); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveWebConfig("", testConfigRevision(t, store, ""), doc, ""); err != nil {
		t.Fatal(err)
	}
	shared, err := localBase(store, ws, nil, true)
	if err != nil || !shared.Runtime.AutoCompact || !f.Runtime.AutoCompact || shared.Runtime.AutoCompactThreshold != f.Runtime.AutoCompactThreshold {
		t.Fatal("different compaction defaults", err)
	}
	raw := strings.Replace(data, `"runtime":{}`, `"runtime":{"autoCompact":false}`, 1)
	explicit, err := fileProject("", []byte(raw), nil, nil, true)
	if err != nil || explicit.Runtime.AutoCompact {
		t.Fatal("explicit opt-out ignored", err)
	}
	last := settings.LastSessionSettings{ModelProfile: "main", ReasoningEffort: "low"}
	last.Orchestrator.Enabled = true
	last.Orchestrator.Execution.Profile = "other"
	last.Orchestrator.Planning.Profile = "main"
	last.Orchestrator.Subagent.Profile = "main"
	prefs, _ := store.WorkspaceDefaults(ws, false)
	prev, _ := prefs.Load()
	if err := prefs.SelectModel(last.ModelProfile); err != nil {
		t.Fatal(err)
	}
	if err := prefs.SetEffort(last.ReasoningEffort); err != nil {
		t.Fatal(err)
	}
	if err := prefs.SetRoles(prev.Orchestrator, last.Orchestrator); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := printModelSource(ws, "", &b); err != nil {
		t.Fatal(err)
	}
	var fields map[string]string
	if json.Unmarshal(b.Bytes(), &fields) != nil || fields["mode"] != "orchestrator" || fields["profile"] != "other" || fields["reasoningEffort"] != "auto" {
		t.Fatal("diagnostic did not use the execution role")
	}
	for _, tc := range []struct{ saved, flag, want, source string }{{"other", "", "other", "workspace"}, {"other", "main", "main", "explicit"}, {"deleted", "", "main", "project"}} {
		if err := prefs.SelectModel(tc.saved); err != nil {
			t.Fatal(err)
		}
		var b bytes.Buffer
		if err := printModelSource(ws, tc.flag, &b); err != nil {
			t.Fatal(err)
		}
		var result map[string]string
		if json.Unmarshal(b.Bytes(), &result) != nil || result["profile"] != tc.want || result["selection"] != tc.source || result["projectDefault"] != "main" || result["workspacePreference"] != tc.saved || (tc.saved == "deleted") != (result["notice"] != "") {
			t.Fatal("wrong model selection", tc)
		}
	}
}
