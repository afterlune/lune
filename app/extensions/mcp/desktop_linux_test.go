package mcp

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/app/internal/host/model"
)

// The launcher starts both processes inside a disposable network and mount namespace.
func TestIsolatedDesktop(t *testing.T) {
	pid := os.Getenv("LUNE_CUA_FIXTURE_PID")
	if pid == "" {
		t.Skip("requires scripts/eval-desktop.sh")
	}
	registry := testRegistry(t)
	cfg := ServerConfig{Transport: TransportStdio, Command: "/driver", Args: []string{"mcp", "--pid", pid}, InheritEnv: []string{"DISPLAY", "XAUTHORITY", "DBUS_SESSION_BUS_ADDRESS", "HOME", "LANG"}}
	manager, err := NewManager(Options{Workspace: t.TempDir(), StateDir: t.TempDir(), ReplaceTools: replaceTestTools(registry), RestoreEnabled: true, Servers: map[string]ServerConfig{"desktop": cfg}})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close(context.Background())
	if err = manager.Enable("desktop"); err != nil {
		t.Fatal(err)
	}
	defs := registry.DefinitionsForCategory("mcp:desktop")
	if len(defs) != 1 {
		t.Fatalf("expected one process-bound tool, got %d", len(defs))
	}
	name := defs[0].(model.FunctionTool).Name
	if !strings.HasPrefix(name, "mcp__desktop__computer_") {
		t.Fatal(name)
	}
	n := 0
	call := func(args string) (string, bool) {
		n++
		r := registry.ExecuteCall(t.Context(), model.OutputFunctionCall{CallID: fmt.Sprint(n), Name: name, Arguments: args})
		var text string
		var image bool
		if r.Output.Text != nil {
			text = *r.Output.Text
		}
		for _, p := range r.Output.Parts {
			switch v := p.(type) {
			case model.InputText:
				text += "\n" + v.Text
			case model.InputImage:
				image = strings.HasPrefix(v.ImageURL, "data:image/")
			}
		}
		return text, image
	}
	observe := func(label string) int {
		var last string
		for range 30 {
			text, image := call("{}")
			last = text
			if i := strings.Index(text, "Current view "); i >= 0 && image && strings.Contains(text, label) && strings.Contains(text, "Lune verification") {
				var v int
				if _, e := fmt.Sscanf(text[i:], "Current view %d", &v); e == nil && v > 0 {
					return v
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("could not observe %s: %.240s", label, last)
		return 0
	}
	before := observe(`"Confirm"`)
	click := fmt.Sprintf(`{"view":%d,"actions":[{"click":{"name":"Confirm"}}]}`, before)
	call(click)
	if observe(`"Confirmed"`) <= before {
		t.Fatal("view did not advance")
	}
	data, err := os.ReadFile("/tmp/clicks")
	if err != nil || string(data) != "ok" {
		t.Fatal("expected one confirmed click", err)
	}
}
