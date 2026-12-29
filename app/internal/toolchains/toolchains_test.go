package toolchains

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestDetectWithOnlyLooksUpCandidates(t *testing.T) {
	root := canonicalTestDir(t)
	goRoot := filepath.Join(root, "Go")
	gitRoot := filepath.Join(root, "Git")
	for _, dir := range []string{filepath.Join(goRoot, "bin"), filepath.Join(gitRoot, "cmd")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	goExe := filepath.Join(goRoot, "bin", "go.exe")
	gitExe := filepath.Join(gitRoot, "cmd", "git.exe")
	for _, path := range []string{goExe, gitExe} {
		if err := os.WriteFile(path, []byte("placeholder"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	lookups := map[string]string{"go": goExe, "git": gitExe}
	var requested []string
	candidates := DetectWith(func(name string) (string, error) {
		requested = append(requested, name)
		path, ok := lookups[name]
		if !ok {
			return "", errors.New("not found")
		}
		return path, nil
	})
	if len(requested) != len(CommonToolchainNames) {
		t.Fatalf("looked up %v; want all common tool names %v", requested, CommonToolchainNames)
	}
	if len(candidates) != 2 {
		t.Fatalf("detected %d candidates: %#v", len(candidates), candidates)
	}
	if candidates[0].Name != "go" || candidates[0].Root != goRoot || candidates[0].Executable != goExe {
		t.Fatalf("Go candidate = %#v", candidates[0])
	}
	if candidates[1].Name != "git" || candidates[1].Root != gitRoot {
		t.Fatalf("Git candidate = %#v", candidates[1])
	}
}

func TestNormalizePathsRequiresDirectoriesAndDeduplicates(t *testing.T) {
	directory := canonicalTestDir(t)
	duplicate := directory
	if runtime.GOOS == "windows" {
		duplicate = filepath.ToSlash(directory)
	}
	normalized, err := NormalizePaths([]string{directory, duplicate})
	if err != nil {
		t.Fatal(err)
	}
	if len(normalized) != 1 {
		t.Fatalf("NormalizePaths returned %d entries; want deduplicated single entry", len(normalized))
	}
	file := filepath.Join(directory, "plain.txt")
	if err := os.WriteFile(file, []byte("content"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := NormalizePaths([]string{file}); err == nil {
		t.Fatal("NormalizePaths succeeded on a file")
	}
	if _, err := NormalizePaths([]string{filepath.Join(canonicalTestDir(t), "missing")}); err == nil {
		t.Fatal("NormalizePaths succeeded on a missing directory")
	}
}

func TestToolchainRoots(t *testing.T) {
	dir := canonicalTestDir(t)
	root := filepath.VolumeName(dir) + string(filepath.Separator)
	roots := []string{root}
	if runtime.GOOS == "windows" {
		roots = append(roots, `\\host\share\`)
	}
	for _, base := range roots {
		for _, name := range []string{"git", "go"} {
			if got := Root(name, filepath.Join(base, "bin", name)); got != "" {
				t.Errorf("detected filesystem root %q for %s", got, name)
			}
			if got := Root(name, filepath.Join(base, "usr", "bin", name)); got != filepath.Join(base, "usr") {
				t.Errorf("unexpected installation at %q for %s", got, name)
			}
		}
	}
	if got, err := NormalizePaths([]string{dir, root}); err == nil || got != nil {
		t.Fatalf("explicit root grant was not rejected: %v, %v", got, err)
	}
	if got := AvailablePaths([]string{root, dir, filepath.Join(dir, "missing"), dir}); !slices.Equal(got, []string{dir}) {
		t.Fatalf("restored grants %v, want only %s", got, dir)
	}
}

func TestToolchainRootSymlink(t *testing.T) {
	dir := canonicalTestDir(t)
	alias := filepath.Join(dir, "alias")
	root := filepath.VolumeName(dir) + string(filepath.Separator)
	if err := os.Symlink(root, alias); err != nil {
		if runtime.GOOS == "windows" {
			t.Skip(err)
		}
		t.Fatal(err)
	}
	if _, err := NormalizePaths([]string{alias}); err == nil || !strings.Contains(err.Error(), "filesystem root") {
		t.Fatalf("normalize symlink to root: %v", err)
	}
	if got := AvailablePaths([]string{dir, alias}); !slices.Equal(got, []string{dir}) {
		t.Fatalf("restored grants %v, want only %s", got, dir)
	}
}

func canonicalTestDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}
