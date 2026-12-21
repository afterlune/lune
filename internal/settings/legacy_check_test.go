package settings

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckNoLegacyUserData(t *testing.T) {
	home := t.TempDir()
	xdg := filepath.Join(home, "xdg-config")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("APPDATA", xdg)

	if err := CheckNoLegacyUserData(); err != nil {
		t.Fatalf("clean home rejected: %v", err)
	}

	// Legacy XDG/APPDATA config fails closed without mentioning lune migrate.
	legacyDir := filepath.Join(xdg, "lune")
	if err := os.MkdirAll(legacyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyDir, "config.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := CheckNoLegacyUserData()
	if err == nil {
		t.Fatal("expected error for legacy user config")
	}
	if strings.Contains(strings.ToLower(err.Error()), "lune migrate") {
		t.Fatalf("error must not mention lune migrate: %v", err)
	}

	// Once ~/.lune/config.json exists, normal operation proceeds.
	newDir := filepath.Join(home, ".lune")
	if err := os.MkdirAll(newDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(newDir, "config.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckNoLegacyUserData(); err != nil {
		t.Fatalf("configured ~/.lune rejected: %v", err)
	}

	// Legacy ~/.local/share/lune/web-host also fails closed when ~/.lune/config.json is absent.
	if err := os.Remove(filepath.Join(newDir, "config.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(legacyDir); err != nil {
		t.Fatal(err)
	}
	webHost := filepath.Join(home, ".local", "share", "lune", "web-host")
	if err := os.MkdirAll(webHost, 0o700); err != nil {
		t.Fatal(err)
	}
	err = CheckNoLegacyUserData()
	if err == nil {
		t.Fatal("expected error for legacy web-host data")
	}
	if strings.Contains(strings.ToLower(err.Error()), "lune migrate") {
		t.Fatalf("error must not mention lune migrate: %v", err)
	}
}
