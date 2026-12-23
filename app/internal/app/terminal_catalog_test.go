package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	modeladapters "github.com/afterlune/lune/app/adapters/model"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/modelauth"
	"github.com/afterlune/lune/app/internal/settings"
)

func TestTerminalCatalogRefreshOrderAndOfflineRestart(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	dir, err := settings.UserSettingsDirectory()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		switch calls.Add(1) {
		case 1:
			fmt.Fprint(w, `{"data":[{"id":"z","display_name":"Zed","context_length":4000},{"id":"a","display_name":"Alpha","context_window":3000},{"id":"z"}]}`)
		case 2:
			http.Error(w, "offline", 503)
		default:
			fmt.Fprint(w, `{"data":[{"id":"a"}]}`)
		}
	}))
	defer server.Close()
	project := core.DefaultProjectConfig()
	project.Models = model.Config{DefaultProfile: "manual", Providers: map[string]model.ProviderConfig{"local": {Protocol: "responses", BaseURL: server.URL + "/v1"}}, Profiles: map[string]model.ModelProfile{"manual": {Provider: "local", Model: "a", ContextWindow: 9000, DisplayName: "Custom"}, "other": {Provider: "local", Model: "unlisted"}}}
	data, err := json.Marshal(project)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.json")
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	store, err := settings.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	manager := modelauth.New(store)
	cat := newTerminalCatalog(store, manager, project)
	client, err := core.New(core.Config{Workspace: t.TempDir(), ProjectConfig: &project, ProtocolAdapters: modeladapters.Adapters()})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close(context.Background())
	if calls.Load() != 0 {
		t.Fatal("cache read contacted provider")
	}
	if err := cat.refresh(t.Context(), client); err != nil {
		t.Fatal(err)
	}
	var newID string
	for _, p := range client.ListModelProfiles() {
		if p.Model == "z" && p.CatalogOrder == 1 && p.DisplayName == "Zed" && p.ContextWindow == 4000 {
			newID = p.Profile
		}
		if p.Model == "a" && (p.CatalogOrder != 2 || p.Profile != "manual" || p.DisplayName != "Custom" || p.ContextWindow != 3000) {
			t.Fatalf("unexpected catalog metadata or window cap: %+v", p)
		}
	}
	if newID == "" || len(client.ListModelProfiles()) != 3 {
		t.Fatalf("refresh: %+v", client.ListModelProfiles())
	}
	var initial core.ProjectConfig
	if err := json.Unmarshal(data, &initial); err != nil {
		t.Fatal(err)
	}
	restarted := newTerminalCatalog(store, manager, initial)
	cached, _, err := withTerminalAccounts(t.Context(), manager, nil, initial)
	if err != nil {
		t.Fatal(err)
	}
	restarted.apply(&cached.Models)
	if cached.Models.Profiles[newID].Model != "z" || calls.Load() != 1 {
		t.Fatal("cached startup missing model")
	}
	if err := restarted.refresh(t.Context(), client); err == nil || len(client.ListModelProfiles()) != 3 {
		t.Fatalf("failed refresh discarded catalog: %v", err)
	}
	if err := restarted.refresh(t.Context(), client); err != nil || len(client.ListModelProfiles()) != 2 {
		t.Fatalf("removed model still available or manual profile lost: %v", err)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(data, after) {
		t.Fatal("refresh modified config")
	}
}
