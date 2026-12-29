package toolchains

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// Candidate is a host PATH lookup result. Detection never
// launches the executable and never modifies file permissions.
type Candidate struct {
	Name       string `json:"name"`
	Executable string `json:"executable"`
	Root       string `json:"root"`
	Note       string `json:"note,omitempty"`
}

// RootInfo explains skipped installations in the interactive clients.
func (c Candidate) RootInfo() string {
	if c.Root == "" {
		return "(skipped: " + c.Note + ")"
	}
	return c.Root
}

var CommonToolchainNames = []string{"go", "node", "npm", "pnpm", "python", "py", "git"}

// Detect discovers installed command toolchains using host PATH.
func Detect() []Candidate {
	return DetectWith(exec.LookPath)
}

// DetectWith discovers installed command toolchains with a custom lookup function.
func DetectWith(lookPath func(string) (string, error)) []Candidate {
	if lookPath == nil {
		return nil
	}
	var candidates []Candidate
	for _, name := range CommonToolchainNames {
		executable, err := lookPath(name)
		if err != nil {
			continue
		}
		absolute, err := filepath.Abs(executable)
		if err != nil {
			continue
		}
		absolute, err = filepath.EvalSymlinks(absolute)
		if err != nil {
			continue
		}
		root := Root(name, absolute)
		candidate := Candidate{Name: name, Executable: absolute, Root: root}
		if root == "" {
			candidate.Note = "cannot grant a filesystem root"
		} else if runtime.GOOS == "windows" && strings.EqualFold(filepath.Clean(root), filepath.Clean(os.Getenv("SystemRoot"))) {
			candidate.Root = ""
			candidate.Note = "py 启动器位于 Windows 目录；请手动选择 Python 安装目录，避免授权整个系统目录。"
		}
		candidates = append(candidates, candidate)
	}
	return candidates
}

// Root returns the installation directory or "" if detection would grant
// a filesystem root (for example, an unmerged /bin/git).
func Root(name, executable string) string {
	dir := filepath.Dir(executable)
	switch strings.ToLower(name) {
	case "go":
		if strings.EqualFold(filepath.Base(dir), "bin") {
			dir = filepath.Dir(dir)
		}
	case "git":
		if base := filepath.Base(dir); strings.EqualFold(base, "cmd") || strings.EqualFold(base, "bin") {
			dir = filepath.Dir(dir)
		}
	case "npm", "pnpm", "python", "py":
		if strings.EqualFold(filepath.Base(dir), "scripts") {
			dir = filepath.Dir(dir)
		}
	}
	if filesystemRoot(dir) {
		return ""
	}
	return dir
}

// The volume includes the server and share for UNC paths.
func filesystemRoot(dir string) bool {
	tail := dir[len(filepath.VolumeName(dir)):]
	return tail == "" || tail == string(filepath.Separator)
}

func resolveDirectory(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", errors.New("command toolchain path must not be empty")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	dir, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", err
	}
	if filesystemRoot(dir) {
		return "", errors.New("cannot grant a filesystem root")
	}
	info, err := os.Stat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("not a directory")
	}
	return dir, nil
}

// NormalizePaths rejects the entire requested change on any invalid grant.
func NormalizePaths(paths []string) ([]string, error) {
	return normalize(paths, false)
}

// AvailablePaths restores only valid saved grants. An empty result remains
// an explicit configuration, even when all the saved paths were skipped.
func AvailablePaths(paths []string) []string {
	roots, _ := normalize(paths, true)
	return roots
}

func normalize(paths []string, restoring bool) ([]string, error) {
	seen := make(map[string]bool, len(paths))
	roots := make([]string, 0, len(paths))
	for _, path := range paths {
		dir, err := resolveDirectory(path)
		if err != nil {
			if !restoring {
				return nil, fmt.Errorf("command toolchain %q: %w", path, err)
			}
			slog.Warn("Skipping saved command toolchain", "path", path, "error", err)
			continue
		}
		key := dir
		if runtime.GOOS == "windows" {
			key = strings.ToLower(key)
		}
		if !seen[key] {
			seen[key] = true
			roots = append(roots, dir)
		}
	}
	return roots, nil
}

// AutoDetectRoots returns validated, deduplicated installation directories.
func AutoDetectRoots() ([]string, error) {
	var roots []string
	for _, c := range Detect() {
		if c.Root != "" {
			roots = append(roots, c.Root)
		}
	}
	return NormalizePaths(roots)
}
