//go:build linux

package app

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/creack/pty"
)

func TestIsolatedCheckout(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	repo := t.TempDir()
	t.Chdir(repo)
	write := func(path, value string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), 0644); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) {
		t.Helper()
		if _, err := gitIn(repo, args...); err != nil {
			t.Fatal(err)
		}
	}
	git("init")
	write("existing", "head\n")
	git("add", "existing")
	git("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-m", "initial")
	write("existing", "dirty\n")
	write("other", "untracked")
	write(".gitignore", "ignored\n")
	write("ignored", "excluded")
	var out bytes.Buffer
	if err := runIsolation([]string{"create"}, nil, &out); err != nil {
		t.Fatal(err)
	}
	tree := strings.TrimSpace(out.String())
	id := filepath.Base(tree)
	for _, p := range []string{"existing", "other"} {
		want, _ := os.ReadFile(p)
		got, e := os.ReadFile(filepath.Join(tree, p))
		if e != nil || !bytes.Equal(want, got) {
			t.Fatal(p, e)
		}
	}
	if _, err := os.Stat(filepath.Join(tree, "ignored")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	out.Reset()
	diff := []string{"diff", id}
	if err := runIsolation(diff, nil, &out); err != nil || out.Len() != 0 {
		t.Fatal(out.String(), err)
	}
	write(filepath.Join(tree, "existing"), "new\n")
	write(filepath.Join(tree, "other"), "replace")
	write(filepath.Join(tree, "added"), "created")
	// The fixture requires an ordinary new file even under a restrictive umask.
	if err := os.Chmod(filepath.Join(tree, "added"), 0644); err != nil {
		t.Fatal(err)
	}
	write("other", "external")
	if err := runIsolation(diff, nil, &out); err != nil || !strings.Contains(out.String(), `conflict "other"`) || !strings.Contains(out.String(), `removed "dirty"`) {
		t.Fatal(out.String(), err)
	}
	if err := runIsolation([]string{"apply", id, "other"}, nil, &out); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatal(err)
	}
	if err := runIsolation([]string{"apply", id, "existing"}, nil, &out); err == nil {
		t.Fatal("missing confirmation")
	}
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()
	for _, args := range [][]string{{"apply", id, "existing"}, {"apply", id, "added"}, {"discard", id}} {
		if args[0] == "discard" {
			// Publication honors the caller's umask. Compare equal permissions
			// first, then introduce an explicit conflict below.
			added, err := os.Stat("added")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(filepath.Join(tree, "added"), added.Mode().Perm()); err != nil {
				t.Fatal(err)
			}
			out.Reset()
			if err := runIsolation(diff, nil, &out); err != nil || strings.Contains(out.String(), `"existing"`) || strings.Contains(out.String(), `"added"`) || !strings.Contains(out.String(), `conflict "other"`) {
				t.Fatal(out.String(), err)
			}
			before, err := os.Stat("existing")
			if err != nil {
				t.Fatal(err)
			}
			out.Reset()
			if err = runIsolation([]string{"apply", id, "existing"}, nil, &out); err != nil || !strings.Contains(out.String(), "already matches") {
				t.Fatal(out.String(), err)
			}
			if after, err := os.Stat("existing"); err != nil || !os.SameFile(before, after) {
				t.Fatal("identical file was rewritten", err)
			}
			write(filepath.Join(tree, "existing"), "another edit")
			if err := runIsolation([]string{"apply", id, "existing"}, nil, &out); err == nil || !strings.Contains(err.Error(), "conflict") {
				t.Fatal("lost baseline protection", err)
			}
			if err := os.Chmod("added", 0400); err != nil {
				t.Fatal(err)
			}
			out.Reset()
			if err := runIsolation(diff, nil, &out); err != nil || !strings.Contains(out.String(), `conflict "added"`) {
				t.Fatal("mode conflict hidden", out.String(), err)
			}
		}
		if _, err = master.WriteString("yes\n"); err != nil {
			t.Fatal(err)
		}
		if err = runIsolation(args, slave, &out); err != nil {
			t.Fatal(args, err)
		}
	}
	for p, want := range map[string]string{"existing": "new\n", "other": "external", "added": "created"} {
		b, e := os.ReadFile(p)
		if e != nil || string(b) != want {
			t.Fatal(p, e)
		}
	}
	if _, err = os.Stat(tree); !os.IsNotExist(err) {
		t.Fatal("checkout not discarded")
	}
}
