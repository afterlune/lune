package platform

import (
	"bytes"
	"crypto/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Run the actual Linux backend with an isolated bus and empty keyring.
// Never query or alter a credential on the desktop running the tests.
func TestPrivateSecretService(t *testing.T) {
	for _, name := range []string{"dbus-daemon", "dbus-send", "gnome-keyring-daemon"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skip("private Secret Service test requires " + name)
		}
	}
	home := t.TempDir()
	bus := "unix:path=" + filepath.Join(home, "bus")
	control := filepath.Join(home, "keyring")
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_RUNTIME_DIR", "XDG_CACHE_HOME"} {
		t.Setenv(key, home)
	}
	t.Setenv("GNOME_KEYRING_CONTROL", control)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", bus)
	start := func(cmd *exec.Cmd) {
		t.Helper()
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	}
	ready := func(name string, check func() bool) {
		t.Helper()
		end := time.Now().Add(5 * time.Second)
		for !check() {
			if time.Now().After(end) {
				t.Fatal(name + " did not start")
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	start(exec.Command("dbus-daemon", "--session", "--nofork", "--address="+bus))
	ready("private bus", func() bool {
		_, err := os.Stat(filepath.Join(home, "bus"))
		return err == nil
	})
	daemon := exec.Command("gnome-keyring-daemon", "--foreground", "--unlock", "--components=secrets", "--control-directory", control)
	daemon.Stdin = strings.NewReader(rand.Text())
	start(daemon)
	ready("private keyring", func() bool {
		b, err := exec.Command("dbus-send", "--session", "--print-reply=literal", "--dest=org.freedesktop.DBus",
			"/org/freedesktop/DBus", "org.freedesktop.DBus.NameHasOwner", "string:org.freedesktop.secrets").Output()
		return err == nil && bytes.Contains(b, []byte("true"))
	})

	p := Profiles{Root: Directory(), Vault: SystemVault{}}
	r := Remote{Address: "wss://test.invalid/v1/runtime", Remember: true}
	for range 2 {
		key := []byte(rand.Text())
		if err := p.Save(r, key); err != nil {
			t.Fatal(err)
		}
		if b, err := p.Vault.Get(r.Address); err != nil || !bytes.Equal(b, key) {
			t.Fatal("wrong stored credential")
		}
		if b, err := os.ReadFile(p.path(r.Address)); err != nil || bytes.Contains(b, key) {
			t.Fatal("profile storage error")
		}
	}
	if err := p.Delete(r); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Vault.Get(r.Address); err == nil {
		t.Fatal("forgotten credential was retained")
	}
}
