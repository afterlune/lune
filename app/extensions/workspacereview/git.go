package workspacereview

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/afterlune/lune/app/internal/filelock"
	"github.com/afterlune/lune/app/tools"
)

type Change struct {
	Path, From, Status string
	Staged, Conflict   bool
}
type Repository struct {
	root                   os.FileInfo
	Branch, Head, Upstream string
	Ahead, Behind          int
	Changes                []Change
	revision               [32]byte
}
type Commit struct{ ID, Subject, Author, Date string }

// The desktop accepts structured operations only. Keep stdout separate from
// diagnostics: warnings must never be interpreted as file names or patches.
func (w *Workspace) git(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"--no-pager", "--literal-pathspecs", "--no-optional-locks", "-c", "core.fsmonitor=false"}, args...)...)
	configureGitWindow(cmd)
	cmd.Dir = w.dir
	cmd.WaitDelay = time.Second
	for _, env := range os.Environ() {
		k, _, _ := strings.Cut(env, "=")
		switch strings.ToUpper(k) {
		case "GIT_WORK_TREE", "GIT_DIR", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_PREFIX", "GIT_TERMINAL_PROMPT":
			continue
		}
		cmd.Env = append(cmd.Env, env)
	}
	cmd.Env = append(cmd.Env, "GIT_TERMINAL_PROMPT=0")
	out := &boundedGitOutput{limit: maxGitOutput, cancel: cancel}
	diag := &boundedGitOutput{limit: 64 << 10, cancel: cancel}
	cmd.Stdout, cmd.Stderr, cmd.Stdin = out, diag, stdin
	err := cmd.Run()
	if out.Exceeded() || diag.Exceeded() {
		return nil, ErrGitOutputLimit
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, ErrGitTimeout
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, exec.ErrNotFound) {
			return nil, errors.New("Git is not installed")
		}
		return nil, fmt.Errorf("git %s: %w", args[0], err)
	}
	return out.Bytes(), nil
}

func (w *Workspace) repository(ctx context.Context) error {
	r, err := w.root()
	if err != nil {
		return err
	}
	r.Close()
	top, err := w.git(ctx, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return errors.New("open a trusted Git repository at its root")
	}
	info, err := os.Stat(strings.TrimSuffix(strings.TrimSuffix(string(top), "\n"), "\r"))
	if err != nil || !os.SameFile(info, w.identity) {
		return errors.New("open the Git repository root to review changes")
	}
	return nil
}

func parseStatus(raw []byte) (Repository, error) {
	var r Repository
	invalid := errors.New("invalid git status")
	fields := bytes.Split(raw, []byte{0})
	for i := 0; i < len(fields); i++ {
		line := string(fields[i])
		if line == "" {
			continue
		}
		if !utf8.ValidString(line) {
			return Repository{}, errors.New("unsupported file name encoding")
		}
		if strings.HasPrefix(line, "# ") {
			key, val, _ := strings.Cut(line[2:], " ")
			switch key {
			case "branch.oid":
				r.Head = val
			case "branch.head":
				r.Branch = val
			case "branch.upstream":
				r.Upstream = val
			case "branch.ab":
				a, b, _ := strings.Cut(val, " ")
				r.Ahead, _ = strconv.Atoi(strings.TrimPrefix(a, "+"))
				r.Behind, _ = strconv.Atoi(strings.TrimPrefix(b, "-"))
			}
			continue
		}
		if strings.HasPrefix(line, "? ") {
			r.Changes = append(r.Changes, Change{Path: line[2:], Status: "?"})
			continue
		}
		count := map[byte]int{'1': 9, '2': 10, 'u': 11}[line[0]]
		if count == 0 {
			return Repository{}, invalid
		}
		parts := strings.SplitN(line, " ", count)
		if len(parts) != count || len(parts[1]) != 2 {
			return Repository{}, invalid
		}
		file := parts[count-1]
		if line[0] == 'u' {
			r.Changes = append(r.Changes, Change{Path: file, Status: parts[1], Conflict: true})
			continue
		}
		from := ""
		if line[0] == '2' {
			i++
			if i >= len(fields) || len(fields[i]) == 0 || !utf8.Valid(fields[i]) {
				return Repository{}, invalid
			}
			from = string(fields[i])
		}
		for j, code := range parts[1] {
			if code == '.' {
				continue
			}
			change := Change{Path: file, Staged: j == 0, Status: string(code)}
			if code == 'R' || code == 'C' {
				change.From = from
			}
			r.Changes = append(r.Changes, change)
		}
	}
	if r.Head == "" || r.Branch == "" {
		return Repository{}, invalid
	}
	return r, nil
}

func (w *Workspace) Status(ctx context.Context) (Repository, error) {
	if err := w.repository(ctx); err != nil {
		return Repository{}, err
	}
	raw, err := w.git(ctx, nil, "status", "--porcelain=v2", "-z", "--branch", "--untracked-files=all", "--renames")
	if err != nil {
		return Repository{}, err
	}
	r, err := parseStatus(raw)
	if err != nil {
		return Repository{}, err
	}
	r.root = w.identity
	r.revision = sha256.Sum256(raw)
	return r, nil
}

func (w *Workspace) paths(c Change) ([]string, error) {
	names := []string{c.Path}
	if c.From != "" {
		names = append(names, c.From)
	}
	for _, name := range names {
		if _, err := w.path(name); err != nil {
			return nil, err
		}
	}
	return names, nil
}

type Preview struct {
	root             os.FileInfo
	Patch, Untracked string
	Binary           bool
	Change           Change
	digest           [32]byte
}

func (w *Workspace) Diff(ctx context.Context, c Change) (Preview, error) {
	var v Preview
	v.Change = c
	if err := w.repository(ctx); err != nil {
		return v, err
	}
	v.root = w.identity
	paths, err := w.paths(c)
	if err != nil {
		return v, err
	}
	if c.Status == "?" {
		root, err := w.root()
		if err != nil {
			return v, err
		}
		defer root.Close()
		file, data, err := tools.ReviewFile(root, w.state, filepath.FromSlash(c.Path))
		if err != nil {
			return v, err
		}
		if file.Version == "" {
			return v, errRefresh
		}
		v.Binary = len(data) > maxEditorFile || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0
		if !v.Binary {
			v.Untracked = string(bytes.TrimPrefix(data, bom))
		}
		v.digest = sha256.Sum256([]byte(file.Version))
		return v, nil
	}
	args := []string{"diff", "--no-ext-diff", "--no-textconv", "--no-color", "--full-index", "--find-renames"}
	if c.Staged {
		args = append(args, "--cached")
	}
	raw, err := w.git(ctx, nil, append(append(args, "--"), paths...)...)
	if err != nil {
		return v, err
	}
	v.Patch = string(raw)
	v.digest = sha256.Sum256(raw)
	return v, nil
}

var errRefresh = errors.New("repository changed; refresh and review again")

// Keep the status check and mutation together across local Lune windows.
// Git also takes its own index lock during the mutation.
func (w *Workspace) lockReviewedIndex(repo Repository) (*filelock.FileLock, error) {
	if w == nil || w.identity == nil || repo.root == nil || !os.SameFile(repo.root, w.identity) || !filepath.IsAbs(w.state) {
		return nil, errRefresh
	}
	lock, err := filelock.AcquireFileLock(filepath.Join(w.state, "git-write.lock"))
	if errors.Is(err, filelock.ErrFileLockInUse) {
		return nil, errRefresh
	}
	return lock, err
}

// ToggleStage operates on the exact file and side the user reviewed.
// Unstaging never restores or removes a working tree file.
func (w *Workspace) ToggleStage(ctx context.Context, repo Repository, shown Preview) error {
	c := shown.Change
	if shown.root == nil || repo.root == nil || !os.SameFile(shown.root, repo.root) {
		return errRefresh
	}
	if c.Conflict {
		return errors.New("resolve conflicts before staging")
	}
	lock, err := w.lockReviewedIndex(repo)
	if err != nil {
		return err
	}
	defer lock.Close()
	current, err := w.Status(ctx)
	if err != nil {
		return err
	}
	if current.revision != repo.revision {
		return errRefresh
	}
	found := false
	for _, change := range current.Changes {
		if change == c {
			found = true
			break
		}
	}
	if !found {
		return errRefresh
	}
	paths, err := w.paths(c)
	if err != nil {
		return err
	}
	p, err := w.Diff(ctx, c)
	if err != nil {
		return err
	}
	if p.digest != shown.digest {
		return errRefresh
	}
	if c.Status == "C" {
		paths = paths[:1]
	}
	args := []string{"add", "--"}
	if c.Staged {
		if current.Head == "(initial)" {
			args = []string{"rm", "--cached", "--"}
		} else {
			args = []string{"restore", "--staged", "--"}
		}
	}
	_, err = w.git(ctx, nil, append(args, paths...)...)
	return err
}

// CommitStaged uses the existing identity, hooks and signing policy. The
// message is passed on stdin and never becomes a process argument.
func (w *Workspace) CommitStaged(ctx context.Context, repo Repository, message string) error {
	if strings.TrimSpace(message) == "" || strings.IndexByte(message, 0) >= 0 || len(message) > 64<<10 {
		return errors.New("invalid commit message")
	}
	lock, err := w.lockReviewedIndex(repo)
	if err != nil {
		return err
	}
	defer lock.Close()
	current, err := w.Status(ctx)
	if err != nil {
		return err
	}
	if current.revision != repo.revision {
		return errRefresh
	}
	staged := false
	for _, f := range current.Changes {
		if f.Conflict {
			return errors.New("unresolved conflicts")
		}
		if f.Staged {
			if _, err := w.paths(f); err != nil {
				return err
			}
			staged = true
		}
	}
	if !staged {
		return errors.New("nothing staged")
	}
	_, err = w.git(ctx, strings.NewReader(message), "commit", "--file=-")
	return err
}
func (w *Workspace) History(ctx context.Context) ([]Commit, error) {
	if err := w.repository(ctx); err != nil {
		return nil, err
	}
	raw, err := w.git(ctx, nil, "log", "-100", "-z", "--format=%H%x00%as%x00%an%x00%s")
	if err != nil {
		return nil, err
	}
	fields := strings.Split(string(raw), "\x00")
	var result []Commit
	for len(fields) >= 4 {
		result = append(result, Commit{ID: fields[0], Date: fields[1], Author: fields[2], Subject: fields[3]})
		fields = fields[4:]
	}
	return result, nil
}
func (w *Workspace) CommitDiff(ctx context.Context, id string) (string, error) {
	if (len(id) != 40 && len(id) != 64) || strings.Trim(id, "0123456789abcdef") != "" {
		return "", errors.New("invalid commit")
	}
	if err := w.repository(ctx); err != nil {
		return "", err
	}
	data, err := w.git(ctx, nil, "show", "--format=", "--no-ext-diff", "--no-textconv", "--no-color", id, "--")
	return string(data), err
}

// RunCheckoutGit runs internal worktree maintenance with an isolated Git
// environment. User commits use Workspace.CommitStaged with normal hooks.
func RunCheckoutGit(dir string, args ...string) (string, error) {
	if len(args) == 0 {
		return "", errors.New("missing Git operation")
	}
	ctx, cancel := context.WithTimeout(context.Background(), maxCollectionTime)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false"}, args...)...)
	configureGitWindow(cmd)
	cmd.Dir = dir
	cmd.WaitDelay = time.Second
	for _, item := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(item), "GIT_") {
			cmd.Env = append(cmd.Env, item)
		}
	}
	out := &boundedGitOutput{limit: maxGitOutput, cancel: cancel}
	cmd.Stdout = out
	err := cmd.Run()
	if out.Exceeded() {
		return "", ErrGitOutputLimit
	}
	if err != nil {
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return string(out.Bytes()), nil
}
