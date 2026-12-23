package stateformat

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenRejectsUnsupportedFormat(t *testing.T) {
	for _, version := range []string{"1", "2", "999"} {
		t.Run("version-"+version, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, markerFile), []byte(version+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := Open(dir); !errors.Is(err, ErrUnsupportedFormat) {
				t.Fatalf("expected ErrUnsupportedFormat for version %s, got %v", version, err)
			}
		})
	}
}

func TestSharedAndExclusiveLocks(t *testing.T) {
	dir := t.TempDir()
	a, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Open(dir)
	if err != nil {
		_ = a.Close()
		t.Fatal(err)
	}
	if _, err := OpenExclusive(dir); err == nil {
		_ = b.Close()
		_ = a.Close()
		t.Fatal("OpenExclusive succeeded while shared locks were held")
	}
	_ = b.Close()
	_ = a.Close()
	ex, err := OpenExclusive(dir)
	if err != nil {
		t.Fatalf("OpenExclusive after release: %v", err)
	}
	_ = ex.Close()
}
