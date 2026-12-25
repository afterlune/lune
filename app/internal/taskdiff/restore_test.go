package taskdiff

import (
	"crypto/sha256"
	"fmt"
	"testing"
)

func TestVerifiedRestore(t *testing.T) {
	hash := func(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }
	for _, pair := range [][2]string{{"hello\n", "bye\n"}, {"", "new"}, {"a\r\nb\r\nc", "a\r\nnew\r\nc"}, {"one\ntwo\nthree", "two\nthree"}, {"no newline", "no newline\n"}, {"a\nb\nc\n", "a\nextra\nb\nc\n"}} {
		before, after := pair[0], pair[1]
		e := Fold(Entry{}, Write{Path: "a", BeforeVersion: "v1", AfterVersion: "v2", BeforeHash: hash(before), AfterHash: hash(after), Captured: true, Before: before, After: after}, MaxBaselineBytes)
		e.Baseline = ""
		if got, err := e.Restore(after, "v2"); err != nil || got != before {
			t.Fatal(pair, err)
		}
		if _, err := e.Restore(after, "v3"); err == nil {
			t.Fatal("external revision")
		}
		if _, err := e.Restore(after+"x", "v2"); err == nil {
			t.Fatal("mismatched contents")
		}
		e.File.Truncated = true
		if _, err := e.Restore(after, "v2"); err == nil {
			t.Fatal("incomplete evidence")
		}
	}
}
