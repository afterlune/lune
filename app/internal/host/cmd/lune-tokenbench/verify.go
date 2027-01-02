package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func installFiles(root string, files map[string]string) error {
	for name, content := range files {
		rel, err := safeRelativePath(name)
		if err != nil {
			return err
		}
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			return err
		}
	}
	return nil
}

func editableFixture(name string) bool { return name == "rules.go" || name == "format.go" }

// Only regular, bounded source files cross the isolation boundary. None of
// the program's caches, tests, module settings or executables are trusted.
func submission(root string, s scenario) (map[string]string, bool) {
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, false
	}
	defer dir.Close()
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != len(s.Files) {
		return nil, false
	}
	files := map[string]string{}
	for name, want := range s.Files {
		info, err := dir.Lstat(name)
		if err != nil || !info.Mode().IsRegular() || info.Size() > 128<<10 {
			return nil, false
		}
		b, err := dir.ReadFile(name)
		if err != nil {
			return nil, false
		}
		if editableFixture(name) {
			files[name] = string(b)
			continue
		}
		if string(b) != want {
			return nil, false
		}
		if name == "go.mod" || name == "main.go" {
			files[name] = want
		}
	}
	return files, true
}

func (l labRuntime) verify(ctx context.Context, root string, s scenario, turn int) ([]checkResult, error) {
	files, valid := submission(root, s)
	return l.verifySubmission(ctx, s, turn, files, valid)
}

func (l labRuntime) verifySubmission(ctx context.Context, s scenario, turn int, files map[string]string, valid bool) ([]checkResult, error) {
	m := s.Turns[turn]
	checks := []checkResult{{Description: fmt.Sprintf("turn %d fixture integrity", turn+1), Passed: valid}, {Description: fmt.Sprintf("turn %d hidden CLI cases", turn+1)}}
	if !valid {
		return checks, nil
	}
	parent, err := os.MkdirTemp("", "lune-judge-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(parent)
	judge, err := l.executor(parent, "judge")
	if err != nil {
		return nil, err
	}
	if s.ID == "tags" {
		// Test both sides of the required refactor independently.
		files["main.go"] = strings.Replace(driver, "fmt.Println(render(transform(scanner.Text())))", `switch scanner.Text() {
		case "@transform":fmt.Println(transform(" Go "))
		case "@render":fmt.Println(render("KeEp"))
		default:fmt.Println(render(transform(scanner.Text())))
		}`, 1)
		m.Input += "@transform\n@render\n"
		m.Want += "go\ntag:KeEp\n"
	}
	if err := installFiles(judge.workspace, files); err != nil {
		return nil, err
	}
	// Compare bytes in the parent. A forged PASS line, an early exit,
	// or edits to a public test cannot satisfy the hidden assertions.
	command := `go build -trimpath -o "$TMPDIR/check" . && printf '%s' '` + strings.ReplaceAll(m.Input, "'", "'\\''") + `' | "$TMPDIR/check"`
	result, err := judge.run(ctx, true, command)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if result.ExitCode == nil {
		return nil, errors.New("hidden verifier did not start")
	}
	// Never copy compiler diagnostics, submitted output or expected bytes
	// into reports. A successful command can still give the wrong answer.
	switch {
	case err != nil || *result.ExitCode != 0:
		checks[1].Failure = "execution_failed"
	case result.OutputTruncated:
		checks[1].Failure = "output_truncated"
	case result.Output != m.Want:
		checks[1].Failure = "output_mismatch"
		checks[1].MismatchLine = firstMismatchLine(result.Output, m.Want)
	default:
		checks[1].Passed = true
	}
	return checks, nil
}

// Count only newlines before the first differing byte. This also locates
// missing output, extra output and a missing final newline, without logging it.
func firstMismatchLine(got, want string) int {
	line := 1
	for i := 0; i < min(len(got), len(want)); i++ {
		if got[i] != want[i] {
			return line
		}
		if got[i] == '\n' {
			line++
		}
	}
	if len(got) != len(want) {
		return line
	}
	return 0
}
