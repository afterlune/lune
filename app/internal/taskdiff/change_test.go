package taskdiff

import (
	"strings"
	"testing"
)

func TestFold(t *testing.T) {
	w := Write{Path: "f", Before: "user\noriginal\n", After: "user\nintermediate\n", BeforeHash: "a", AfterHash: "b", BeforeVersion: "v1", AfterVersion: "v2", Captured: true}
	first := Fold(Entry{}, w, MaxBaselineBytes)
	if !first.Visible() || first.File.Added != 1 || first.File.Removed != 1 {
		t.Fatal(first.File)
	}
	w.Before, w.BeforeHash, w.BeforeVersion = w.After, "b", "v2"
	w.After, w.AfterHash, w.AfterVersion = "user\nfinal\n", "c", "v3"
	final := Fold(first, w, 0)
	if final.Baseline != first.Baseline || final.File.Removed != 1 || len(final.File.Lines) != 3 || final.File.Lines[1].Text != "original" || final.File.Lines[2].Text != "final" {
		t.Fatal(final.File)
	}
	w.After, w.AfterHash = first.Baseline, "a"
	if Fold(first, w, 0).Visible() {
		t.Fatal("reverted change still visible")
	}
	w.BeforeVersion = "user"
	mixed := Fold(first, w, MaxBaselineBytes)
	if !mixed.Visible() || mixed.File.Kind != "mixed" || len(mixed.File.Lines) > 0 || mixed.Baseline != "" {
		t.Fatal("attributed external change")
	}
	w.BeforeHash, w.Before, w.After = "", "", ""
	if created := Fold(Entry{}, w, 0); !created.Visible() || created.File.Kind != "created" {
		t.Fatal("lost empty created file")
	}
}

func TestLimits(t *testing.T) {
	w := Write{Path: "f", Before: "old", BeforeHash: "a", AfterHash: "b", AfterVersion: "v2", Captured: true}
	if e := Fold(Entry{}, w, 2); e.File.Omitted != "budget" || e.Baseline != "" {
		t.Fatal(e)
	}
	w.After = "a\x00"
	if e := Fold(Entry{}, w, 10); e.File.Omitted != "binary" || e.Baseline != "" {
		t.Fatal(e)
	}
	w.After = strings.Repeat("a", MaxSourceBytes+1)
	if e := Fold(Entry{}, w, 10); e.File.Omitted != "size" || e.Baseline != "" {
		t.Fatal(e)
	}
	w.After = strings.Repeat("\n", MaxSourceBytes)
	if e := Fold(Entry{}, w, 10); e.File.Omitted != "size" || e.Baseline != "" {
		t.Fatal("unbounded line index")
	}
	w.After = strings.Repeat("line\n", 1000)
	if e := Fold(Entry{}, w, 10); !e.File.Truncated || e.File.Added != 1000 || len(e.File.Lines) > 512 {
		t.Fatal("unbounded diff")
	}
}
