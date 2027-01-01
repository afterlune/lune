package workbench

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/desktop/internal/client"
	"github.com/afterlune/lune/desktop/internal/testservice"
	"github.com/egoist/mygo/ui"
)

func TestLocalSettingsRoundTrip(t *testing.T) {
	key := rand.Text()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" || r.Header.Get("Authorization") != "Bearer "+key {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":[{"id":"fixture"}]}`)
	}))
	t.Cleanup(provider.Close)
	svc := testservice.Start(t, provider.URL)
	if runtime.GOOS != "linux" {
		t.Skip("encrypted local credential test uses isolated Linux file storage")
	}
	ctx, core := svc.Context, svc.Core
	revision := func(scope string) string {
		var v client.Config
		if err := core.Request(ctx, "config/get", client.Params{"scope": scope}, &v); err != nil {
			t.Fatal(err)
		}
		return v.Revision
	}
	doc := client.Params{
		"models": client.Params{
			"providers":      client.Params{"catalog": client.Params{"protocol": "responses", "baseURL": provider.URL, "apiKey": key}},
			"profiles":       client.Params{"test": client.Params{"provider": "catalog", "model": "fixture"}},
			"defaultProfile": "test",
		},
		"runtime": client.Params{"recovery": "auto"},
	}
	path := filepath.Join(svc.Home, "input.json")
	b, _ := json.Marshal(doc)
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
	imported, err := client.Import(ctx, core, path)
	if err != nil {
		t.Fatal(err)
	}
	b, _ = json.Marshal(imported)
	if bytes.Contains(b, []byte(key)) || imported.ID == "" {
		t.Fatal("credentials reached import preview")
	}
	if err = core.Request(ctx, "config/save", client.Params{"revision": revision(""), "scope": "", "document": imported.Document, "importId": imported.ID}, nil); err != nil {
		t.Fatal(err)
	}
	var v client.Config
	if err = core.Request(ctx, "config/get", client.Params{"scope": ""}, &v); err != nil {
		t.Fatal(err)
	}
	b, _ = json.Marshal(v)
	if bytes.Contains(b, []byte(key)) || !slices.Contains(v.SavedKeys, "catalog") {
		t.Fatal("expected credential reference only")
	}
	d := editorFor(nil, "", v)
	section(d.doc, "runtime")["recovery"] = "safe"
	if err = core.Request(ctx, "config/save", client.Params{"revision": d.view.Revision, "document": d.doc}, nil); err != nil {
		t.Fatal(err)
	}
	var models struct{ Models []client.ProviderModel }
	if err = core.Request(ctx, "providers/models", client.Params{"provider": "catalog"}, &models); err != nil || len(models.Models) != 1 || models.Models[0].ID != "fixture" {
		t.Fatal("provider discovery after settings change", err)
	}
	var test client.TestResult
	if err = core.Request(ctx, "providers/test", client.Params{"provider": "catalog", "protocol": "responses", "baseURL": provider.URL}, &test); err != nil || !test.OK {
		t.Fatal("provider test", err)
	}
	if err = core.Request(ctx, "config/save", client.Params{"revision": revision(svc.Workspace), "scope": svc.Workspace, "document": client.Params{"runtime": client.Params{"recovery": "off"}}}, nil); err != nil {
		t.Fatal(err)
	}
	var workspace client.Config
	if err = core.Request(ctx, "config/get", client.Params{"scope": svc.Workspace}, &workspace); err != nil || value(object(workspace.Document, "runtime"), "recovery") != "off" {
		t.Fatal("workspace recovery", err)
	}
	if err = core.Request(ctx, "config/reset", client.Params{"revision": workspace.Revision, "scope": svc.Workspace}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestProfileChoiceDoesNotChangePermissionDefaults(t *testing.T) {
	local := settingsRequest("s", client.Params{"modelProfile": "a", "reasoningEffort": "medium"}, true)
	if local["rememberModel"] != true || local["rememberEffort"] != true {
		t.Fatal("local choice was not remembered")
	}
	for _, r := range []client.Params{settingsRequest("s", client.Params{"permissionMode": "workspace"}, true), settingsRequest("s", client.Params{"modelProfile": "a"}, false)} {
		if r["rememberModel"] != false || r["rememberEffort"] != false {
			t.Fatal("unexpected default mutation")
		}
	}
	for _, n := range []string{"-1", "2.1", "9223372036854775807m"} {
		if _, err := parseLimit(n); err == nil {
			t.Fatal(n)
		}
	}
}

func TestAdvancedEditorDoesNotRevealOrRetargetPendingCredentials(t *testing.T) {
	secret := rand.Text()
	d := editorFor(nil, "", client.Config{})
	d.providers["p"] = client.Params{"apiKey": secret, "protocol": "responses", "baseURL": "https://example.org"}
	d.doc["mcpServers"] = client.Params{"fixture": client.Params{"env": client.Params{"TEST": secret}}}
	public := d.publicDocument()
	b, _ := json.Marshal(public)
	if bytes.Contains(b, []byte(secret)) {
		t.Fatal("private value exposed to the text editor")
	}
	if err := d.editDocument(string(b)); err != nil {
		t.Fatal(err)
	}
	provider := object(object(object(d.doc, "models"), "providers"), "p")
	if provider["apiKey"] != secret || d.doc["mcpServers"] == nil {
		t.Fatal("pending private settings lost")
	}
	object(object(object(public, "models"), "providers"), "p")["baseURL"] = "https://example.net"
	b, _ = json.Marshal(public)
	if err := d.editDocument(string(b)); err == nil {
		t.Fatal("endpoint changed under a pending key")
	}
}

func TestModelSourceDialogDoesNotContactProvider(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("inspecting a profile requested the provider") }))
	t.Cleanup(server.Close)
	privatePath := rand.Text()
	svc := testservice.Start(t, server.URL+"/"+privatePath)
	w, tt := testerWindow(t, svc)
	waitUI(t, w, tt, func() bool { return w.canSubmit() && w.selection.defaults.Peek() != nil })
	w.chooseModel()
	tt.Advance(350 * time.Millisecond)
	if err := tt.Click("Model source"); err != nil {
		t.Fatal(err)
	}
	waitUI(t, w, tt, func() bool { return slices.Contains(tt.Texts(), server.URL) })
	text := strings.Join(tt.Texts(), "\n")
	if strings.Contains(text, privatePath) || !strings.Contains(text, "config.json") || !strings.Contains(text, "fixture") {
		t.Fatal("incorrect or unsafe source fields")
	}
	w.selection.defaults.Set(&client.Session{Settings: client.SessionSettings{ModelProfile: "not-configured"}})
	w.showModelSource()
	waitUI(t, w, tt, func() bool { return slices.Contains(tt.Texts(), "Model unavailable · check settings and sign-in") })
}

func TestSettingsConflictAndDiscard(t *testing.T) {
	svc := testservice.Start(t, "http://127.0.0.1:1")
	w, tt := testerWindow(t, svc)
	waitUI(t, w, tt, w.canSubmit)
	fetch := func() client.Config {
		var cfg client.Config
		if err := svc.Core.Request(t.Context(), "config/get", client.Params{"scope": ""}, &cfg); err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	d := editorFor(w, "", fetch())
	section(d.doc, "runtime")["recovery"] = "safe"
	d.open()
	tt.Advance(350 * time.Millisecond)
	tt.Key(0, ui.KeyEscape)
	tt.Advance(350 * time.Millisecond)
	if page := w.dialog.Peek(); page == nil || page.title != "Discard unsaved settings?" {
		t.Fatal("escape lost draft")
	}
	tt.Key(0, ui.KeyEscape)
	tt.Advance(350 * time.Millisecond)
	if page := w.dialog.Peek(); page == nil || page.settings != d {
		t.Fatal("escape on discard did not return to draft")
	}
	other := editorFor(w, "", fetch())
	section(other.doc, "runtime")["recovery"] = "off"
	if err := svc.Core.Request(t.Context(), "config/save", client.Params{"scope": "", "revision": other.view.Revision, "document": other.doc}, nil); err != nil {
		t.Fatal(err)
	}
	d.save(false)
	waitUI(t, w, tt, func() bool { return !d.saving })
	tt.Advance(350 * time.Millisecond)
	if !d.conflict || value(object(d.doc, "runtime"), "recovery") != "safe" || value(object(fetch().Document, "runtime"), "recovery") != "off" {
		t.Fatal("concurrent settings edit lost")
	}
	if err := tt.Click("Reload saved settings"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(350 * time.Millisecond)
	if err := tt.Click("Discard"); err != nil {
		t.Fatal(err)
	}
	waitUI(t, w, tt, func() bool {
		return w.dialog.Peek() != nil && w.dialog.Peek().settings != nil && w.dialog.Peek().settings != d
	})
	if w.dialog.Peek().settings.changed() {
		t.Fatal("fresh settings marked as modified")
	}
}

func TestProviderFormPinsPendingCredential(t *testing.T) {
	svc := testservice.Start(t, "http://127.0.0.1:1")
	w, tt := testerWindow(t, svc)
	waitUI(t, w, tt, w.canSubmit)
	d := editorFor(w, "", client.Config{})
	d.providers["p"] = client.Params{"apiKey": rand.Text(), "protocol": "responses", "baseURL": "https://old.invalid"}
	d.provider("p")
	tt.Advance(360 * time.Millisecond)
	if err := tt.Focus("Base URL"); err != nil {
		t.Fatal(err)
	}
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("https://new.invalid")
	tt.Frame()
	if err := tt.Click("Apply to draft"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if value(object(d.providers, "p"), "baseURL") != "https://old.invalid" || w.task.errorText.Peek() == "" {
		t.Fatal("pending credential followed another endpoint")
	}
}
