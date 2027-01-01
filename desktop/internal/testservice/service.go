// Package testservice runs an isolated embedded runtime for integration tests.
package testservice

import (
	"context"
	"fmt"
	"github.com/afterlune/lune/app/local"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

type Service struct {
	Context                   context.Context
	Workspace, Home, Bin, PTY string
	Core                      *local.Host
}

func Start(t *testing.T, url string) Service {
	t.Helper()
	bin := os.Getenv("LUNE_TEST_BIN")
	if bin == "" {
		t.Skip("set LUNE_TEST_BIN to the directory of the built helpers")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	t.Cleanup(cancel)
	helper := filepath.Join(bin, "lune-sandbox")
	tmp := "/tmp"
	if runtime.GOOS == "windows" {
		helper += ".exe"
		tmp = ""
	}
	home, err := os.MkdirTemp(tmp, "ln-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	for _, env := range []string{"HOME", "USERPROFILE", "APPDATA", "XDG_CONFIG_HOME", "LOCALAPPDATA"} {
		t.Setenv(env, home)
	}
	if runtime.GOOS == "linux" {
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+filepath.Join(home, "offline"))
	}
	workspace := filepath.Join(home, "test project")
	for _, p := range []string{workspace, filepath.Join(home, ".lune")} {
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	config := fmt.Sprintf(`{"models":{"providers":{"test":{"protocol":"responses","baseURL":%q}},"profiles":{"fixture":{"provider":"test","model":"fixture"}},"defaultProfile":"fixture"},"runtime":{},"extensions":{}}`, url)
	if err = os.WriteFile(filepath.Join(home, ".lune", "config.json"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	host, err := local.Open(helper, filepath.Join(bin, "engram"+filepath.Ext(helper)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		if err := host.Close(cleanup); err != nil {
			t.Error(err)
		}
	})
	return Service{Context: ctx, Workspace: workspace, Home: home, Bin: bin, Core: host, PTY: filepath.Join(bin, "lune-pty"+filepath.Ext(helper))}
}
