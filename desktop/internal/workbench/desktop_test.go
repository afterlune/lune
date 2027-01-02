package workbench

import (
	"bytes"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/app/local"
	"github.com/afterlune/lune/desktop/internal/client"
	"github.com/afterlune/lune/desktop/internal/platform"
	"github.com/afterlune/lune/desktop/internal/testservice"
	"github.com/egoist/mygo/transfer"
	"github.com/egoist/mygo/ui"
)

func TestActionSearchClipboardAndDialogs(t *testing.T) {
	w := New(platform.Bundle{}, "test", "")
	defer w.Close()
	w.dir.Set(t.TempDir())
	tt := ui.NewTester(w.View, 1060, 725)
	defer tt.Close()
	tt.Frame()
	if err := tt.Focus("Message"); err != nil {
		t.Fatal(err)
	}
	tt.Type("/reco")
	tt.Key(0, ui.KeyTab)
	if w.input.Peek() != "/recovery " {
		t.Fatal(w.input.Peek())
	}
	tt.Key(ui.Cmd, ui.KeyK)
	tt.Advance(250 * time.Millisecond)
	if w.dialog.Peek() == nil || w.dialog.Peek().title != "Commands" {
		t.Fatal("command palette failed to open")
	}
	tt.Key(0, ui.KeyEscape)
	tt.Advance(300 * time.Millisecond)
	if w.dialog.Peek() != nil || w.input.Peek() != "/recovery " {
		t.Fatal("dismissal lost current draft")
	}
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 8, 9))); err != nil {
		t.Fatal(err)
	}
	tt.SetClipboardData(transfer.New(transfer.NewItem(transfer.Bytes(transfer.PNG, b.Bytes()))))
	if err := tt.Focus("Message"); err != nil {
		t.Fatal(err)
	}
	tt.Key(ui.Cmd, ui.KeyV)
	if len(w.files.Peek()) != 1 || !bytes.Equal(w.files.Peek()[0].Data, b.Bytes()) {
		t.Fatal("paste did not attach the clipboard image")
	}
	tt.SetClipboard("edited")
	tt.Key(ui.Cmd, ui.KeyV)
	if !strings.Contains(w.input.Peek(), "edited") {
		t.Fatal("normal clipboard paste was consumed")
	}
	for _, a := range actions {
		cmd, arg := parseAction(a.name + " value")
		if cmd.name != a.name || arg != "value" {
			t.Fatal(a.name)
		}
		if chinese[a.description] == "" {
			t.Error("missing command translation", a.description)
		}
	}
	if cmd, _ := parseAction("/home/user/file.txt"); cmd.name != "" {
		t.Fatal("file path mistaken for action")
	}
	w.remote.Set(true)
	if len(w.actions("terminal")) != 0 {
		t.Fatal("remote shell exposed")
	}
	w.remote.Set(false)
	w.view.Set(&client.View{})
	w.view.Peek().Session.Settings.ModelProfile = "stored"
	v := *w.view.Peek()
	v.State.Task.Model = "running"
	w.view.Set(&v)
	if w.modelLabel() != "running" {
		t.Fatal("active task model not shown")
	}
}

func TestPaletteIncludesNavigationAndSettings(t *testing.T) {
	w := New(platform.Bundle{}, "test", "")
	defer w.Close()
	w.sessions.Set([]client.Session{{ID: "a", Title: "中文任务"}, {ID: "b", Title: "中文", Archived: true}})
	w.nav.spaces.Set([]local.Workspace{{Name: "中文", Path: "/projects/fixture"}})
	w.tree.index.Set(&pathIndex{files: []string{"中文.md"}})
	got := w.paletteItems("中文")
	want := []paletteItem{{"session", "a", "中文任务"}, {"workspace", "/projects/fixture", "/projects/fixture"}, {"file", "中文.md", "中文.md"}}
	if !slices.Equal(got, want) {
		t.Fatal(got)
	}
	if !slices.Contains(w.paletteItems("runtime"), paletteItem{"settings", "Runtime", tr("Runtime")}) {
		t.Fatal("missing runtime settings")
	}
}

func TestSlashShortcutsAndUnavailableCommands(t *testing.T) {
	w := New(platform.Bundle{}, "test", "")
	defer w.Close()
	for short, command := range map[string]string{
		"/agent": "/agents", "/term": "/terminal", "/perm": "/permissions", "/rename": "/title", "/delete": "/drop",
	} {
		a, arg := parseAction(short + "\tinput with spaces ")
		if a.name != command || arg != "input with spaces" {
			t.Errorf("%q parsed as %q %q", short, a.name, arg)
		}
		if !slices.ContainsFunc(w.actions(short), func(a action) bool { return a.name == command }) {
			t.Errorf("missing %q in command search", short)
		}
	}
	w.peer = &client.Client{Hello: client.Hello{Capabilities: []string{"turn.plan"}}}
	w.ready.Set(true)
	if !slices.ContainsFunc(w.actions("/"), func(a action) bool { return a.name == "/plan" }) ||
		slices.ContainsFunc(w.actions("/"), func(a action) bool { return a.name == "/permissions" }) {
		t.Fatal("commands do not reflect the connected service")
	}
	w.input.Set("/perm read-only")
	w.send()
	if !strings.Contains(w.notice.Peek(), "/permissions") || w.sending.Peek() || w.input.Peek() != "/perm read-only" {
		t.Fatal("unsupported command was sent or discarded")
	}
	w.run("/ps", "unexpected")
	if !strings.Contains(w.notice.Peek(), "Invalid argument") {
		t.Fatal("unvalidated command arguments")
	}
}

func TestSessionChoicesAndBudgetProjection(t *testing.T) {
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { messageReply(w, 1, "Done") }))
	t.Cleanup(model.Close)
	svc := testservice.Start(t, model.URL)
	w, tt := testerWindow(t, svc)
	waitUI(t, w, tt, func() bool {
		return w.canSubmit() && len(w.selection.models.Peek()) != 0 && len(w.selection.permissions.Peek().Modes) > 0
	})
	if !slices.Contains(w.selection.permissions.Peek().Modes, "read-only") {
		t.Fatal("missing offered permissions")
	}
	w.setOptions(client.Params{"modelProfile": "fixture", "reasoningEffort": "low", "permissionMode": "read-only", "recovery": "safe", "contextWindow": 48000})
	if w.selected.Peek() != "" {
		t.Fatal("options created a source")
	}
	waitUI(t, w, tt, w.canSubmit)
	w.input.Set("Check actual model")
	w.send()
	waitUI(t, w, tt, func() bool {
		return w.canSubmit() && w.view.Peek() != nil && w.view.Peek().LastResult.Status == "completed"
	})
	first := w.view.Peek().Session
	s := first.Settings
	if s.PermissionMode != "read-only" || s.ReasoningEffort != "low" || s.Recovery != "safe" || s.ContextWindow == nil || *s.ContextWindow != 48000 {
		t.Fatalf("lost session choices: %+v", s)
	}
	if r := first.LastRequest(); r == nil || r.Model != "fixture" || r.Usage.Input != 64 {
		t.Fatalf("model usage unavailable %+v", r)
	}
	w.newSession()
	waitUI(t, w, tt, func() bool { return w.canSubmit() && w.selection.defaults.Peek() != nil })
	if w.selected.Peek() != "" || w.selectionLabel() != "fixture · low" || w.settings().PermissionMode == "read-only" {
		t.Fatal("draft preview differs from effective defaults")
	}
	w.input.Set("Fresh session")
	w.send()
	waitUI(t, w, tt, func() bool {
		return w.canSubmit() && w.view.Peek() != nil && w.view.Peek().LastResult.Status == "completed"
	})
	next := w.view.Peek().Session.Settings
	if next.ReasoningEffort != "low" || next.ModelProfile != "fixture" || next.PermissionMode == "read-only" || next.Recovery == "safe" {
		t.Fatalf("wrong settings inherited: %+v", next)
	}
}

func TestTranslatedFormats(t *testing.T) {
	slots := regexp.MustCompile(`%[.0-9]*[dsf]`)
	for en, zh := range chinese {
		if !reflect.DeepEqual(slots.FindAllString(en, -1), slots.FindAllString(zh, -1)) {
			t.Fatal(en)
		}
	}
}
