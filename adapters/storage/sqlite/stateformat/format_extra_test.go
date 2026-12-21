package stateformat

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenRejectsLegacyDatabaseFiles(t *testing.T) {
	for _, name := range []string{"sessions.db", "checkpoints-v10.db", "executions-v3.db", "executions-v2.db"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, name), []byte("legacy"), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := Open(dir); !errors.Is(err, ErrUnsupportedFormat) {
				t.Fatalf("expected ErrUnsupportedFormat for %s, got %v", name, err)
			}
		})
	}
}
