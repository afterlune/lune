package platform

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestPrivateStoreReopenAndContention(t *testing.T) {
	dir := t.TempDir()
	a, err := OpenPrivate(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	marker := "private editor draft 中文"
	rev, err := a.Put("draft", "session", 0, marker)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "desktop.db"))
	if err != nil || bytes.Contains(raw, []byte(marker)) {
		t.Fatal("unencrypted draft", err)
	}
	b, err := OpenPrivate(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	var value string
	if got, e := b.Get("draft", "session", &value); e != nil || got != rev || value != marker {
		t.Fatal("reopen", e)
	}
	if _, e := b.Put("draft", "session", rev, "new"); e != nil {
		t.Fatal(e)
	}
	if _, e := a.Put("draft", "session", rev, nil); !errors.Is(e, ErrStale) {
		t.Fatal("deleted competing draft", e)
	}
	if _, err := b.db.Exec("UPDATE items SET body=zeroblob(60)"); err != nil {
		t.Fatal(err)
	}
	if _, e := b.Get("draft", "session", &value); !errors.Is(e, ErrVault) {
		t.Fatal("corrupt record accepted")
	}
}

func TestPrivateTransactionRollback(t *testing.T) {
	db, err := OpenPrivate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	err = db.Atomic(func(tx PrivateTx) error {
		if _, e := tx.Put("test", "a", 0, "value"); e != nil {
			return e
		}
		return tx.Check("test", "b", 999)
	})
	rows, readErr := Records[string](db, "test")
	if !errors.Is(err, ErrStale) || readErr != nil || len(rows) != 0 {
		t.Fatal(err, readErr, len(rows))
	}
}
