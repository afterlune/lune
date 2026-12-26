package app

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	"github.com/afterlune/lune/app/adapters/storage/sqlite/session"
	"github.com/afterlune/lune/app/extensions/workspace"
	"github.com/afterlune/lune/app/internal/filelock"
	"github.com/afterlune/lune/app/internal/taskdiff"
	"github.com/afterlune/lune/app/tools"
)

// A worktree isolates edits, not privileges. Keep its baseline outside the
// checkout, and never derive a destination from the working tree's .git file.
type checkout struct {
	Origin, Tree, OriginID, TreeID string
	Base                           map[string]tools.ReviewedFile
}

func gitIn(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false"}, args...)...)
	cmd.Dir = dir
	for _, item := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(item), "GIT_") {
			cmd.Env = append(cmd.Env, item)
		}
	}
	b, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return string(b), nil
}
func projectFiles(path string) ([]string, error) {
	list, err := gitIn(path, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	paths := map[string]bool{}
	for _, n := range strings.Split(list, "\x00") {
		if n == "" || n == ".lune" || strings.HasPrefix(n, ".lune/") {
			continue
		}
		if !utf8.ValidString(n) || !filepath.IsLocal(n) {
			return nil, errors.New("unsupported repository path")
		}
		paths[filepath.FromSlash(n)] = true
	}
	var result []string
	for n := range paths {
		result = append(result, n)
	}
	slices.Sort(result)
	return result, nil
}

func createCheckout(root *os.Root, state string) (string, error) {
	top, err := gitIn(root.Name(), "rev-parse", "--show-toplevel")
	if err != nil || filepath.Clean(strings.TrimSuffix(top, "\n")) != root.Name() {
		return "", errors.New("isolation requires a Git repository root with a commit")
	}
	originID, err := workspace.FilesystemIdentity(root.Name())
	if err != nil {
		return "", err
	}
	files, err := projectFiles(root.Name())
	if err != nil {
		return "", err
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	if rel, e := filepath.Rel(root.Name(), cache); e == nil && filepath.IsLocal(rel) {
		return "", errors.New("isolation directory would be inside source workspace")
	}
	parent := filepath.Join(cache, "lune", "worktrees")
	if err = os.MkdirAll(parent, 0700); err != nil {
		return "", err
	}
	var nonce [16]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return "", err
	}
	id := hex.EncodeToString(nonce[:])
	tree := filepath.Join(parent, id)
	if _, err = gitIn(root.Name(), "worktree", "add", "--no-checkout", "--detach", tree, "HEAD"); err != nil {
		return "", err
	}
	complete := false
	defer func() {
		if !complete {
			_, _ = gitIn(root.Name(), "worktree", "remove", "--force", tree)
		}
	}()
	treeID, err := workspace.FilesystemIdentity(tree)
	if err != nil {
		return "", err
	}
	c := checkout{root.Name(), tree, originID, treeID, map[string]tools.ReviewedFile{}}
	if _, err = gitIn(tree, "read-tree", "HEAD"); err != nil {
		return "", err
	}
	for _, name := range files {
		f, data, e := tools.ReviewFile(root, state, name)
		if e != nil {
			return "", e
		}
		if f.Version == "" {
			continue
		}
		path := filepath.Join(tree, name)
		if e = os.MkdirAll(filepath.Dir(path), 0700); e != nil {
			return "", e
		}
		if e = os.WriteFile(path, data, f.Mode); e != nil {
			return "", e
		}
		if e = os.Chmod(path, f.Mode); e != nil {
			return "", e
		}
		c.Base[name] = f
	}
	bytes, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	if err = os.WriteFile(filepath.Join(state, id+".json"), bytes, 0600); err != nil {
		return "", err
	}
	complete = true
	return tree, nil
}

func openCheckout(origin, state, id string) (checkout, error) {
	var c checkout
	if d, e := hex.DecodeString(id); e != nil || len(d) != 16 {
		return c, errors.New("invalid isolation ID")
	}
	data, err := os.ReadFile(filepath.Join(state, id+".json"))
	if err != nil {
		return c, err
	}
	if err = json.Unmarshal(data, &c); err != nil {
		return c, err
	}
	originID, e := workspace.FilesystemIdentity(origin)
	treeID, f := workspace.FilesystemIdentity(c.Tree)
	if e != nil || f != nil || c.Origin != origin || c.OriginID != originID || filepath.Base(c.Tree) != id || treeID != c.TreeID {
		return c, errors.New("workspace identity changed")
	}
	return c, nil
}
func (c checkout) diff(source, tree *os.Root, state string, out io.Writer) error {
	files, err := projectFiles(c.Tree)
	if err != nil {
		return err
	}
	for n := range c.Base {
		files = append(files, n)
	}
	slices.Sort(files)
	for _, name := range slices.Compact(files) {
		base := c.Base[name]
		edited, data, err := tools.ReviewFile(tree, state, name)
		if err != nil {
			return err
		}
		if edited.Hash == base.Hash && edited.Mode == base.Mode {
			continue
		}
		current, original, err := tools.ReviewFile(source, state, name)
		if err != nil {
			return err
		}
		// Equal bytes and permissions leave no difference to publish. Keep
		// the original version fence for any subsequent edit.
		if current.Hash == edited.Hash && current.Mode == edited.Mode {
			continue
		}
		kind := "modified"
		switch {
		case current != base:
			kind = "conflict"
		case edited.Version == "":
			kind = "deleted"
		case base.Version == "":
			kind = "created"
		case base.Mode != edited.Mode:
			kind = "mode changed"
		}
		fmt.Fprintf(out, "%s %q\n", kind, name)
		if kind == "conflict" {
			continue
		}
		if d := taskdiff.Preview(name, string(original), string(data)); d != nil {
			for _, line := range d.Changes[0].Lines {
				if line.Kind != "context" {
					fmt.Fprintf(out, "  %s %q\n", line.Kind, line.Text)
				}
			}
			if d.Changes[0].Truncated {
				fmt.Fprintln(out, "  preview truncated")
			}
		} else {
			fmt.Fprintln(out, "  preview omitted")
		}
	}
	return nil
}

func runIsolation(args []string, stdin *os.File, out io.Writer) error {
	usage := errors.New("usage: lune isolate create | diff ID | apply ID PATH | discard ID | restore SESSION EXECUTION PATH")
	if len(args) == 0 {
		return usage
	}
	workspacePath, err := workspace.CanonicalPath(".")
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(workspacePath)
	if err != nil {
		return err
	}
	defer root.Close()
	state, err := workspace.StateDir(workspacePath)
	if err != nil {
		return err
	}
	dir := filepath.Join(state, "isolations")
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	lock, err := filelock.AcquireFileLock(filepath.Join(dir, "lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	confirm := func(action string) error {
		if !isTerminal(stdin) {
			return errors.New("interactive confirmation required")
		}
		fmt.Fprintf(out, "%s. Type yes to confirm: ", action)
		line, err := bufio.NewReader(stdin).ReadString('\n')
		if err != nil || strings.TrimSpace(line) != "yes" {
			return errors.New("cancelled")
		}
		return nil
	}
	ctx := context.Background()
	switch args[0] {
	case "create":
		if len(args) != 1 {
			return usage
		}
		path, err := createCheckout(root, dir)
		if err == nil {
			fmt.Fprintln(out, path)
		}
		return err
	case "restore":
		if len(args) != 4 {
			return usage
		}
		name := filepath.FromSlash(args[3])
		e, err := session.ConfirmedChange(ctx, filepath.Join(state, sqlite.DatabaseFile), workspacePath, args[1], args[2], filepath.ToSlash(name))
		if err != nil {
			return err
		}
		current, bytes, err := tools.ReviewFile(root, state, name)
		if err != nil {
			return err
		}
		before, err := e.Restore(string(bytes), current.Version)
		if err != nil {
			return err
		}
		if err = confirm(fmt.Sprintf("Restore %q to its exact pre-task contents", name)); err != nil {
			return err
		}
		return tools.ApplyReviewedFile(ctx, root, state, name, current.Version, []byte(before))
	}
	if len(args) < 2 {
		return usage
	}
	id := args[1]
	c, err := openCheckout(workspacePath, dir, id)
	if err != nil {
		return err
	}
	if args[0] == "discard" && len(args) == 2 {
		if err = confirm(fmt.Sprintf("Permanently discard the entire isolated checkout %q, including untracked and ignored files", c.Tree)); err != nil {
			return err
		}
		if _, err = openCheckout(workspacePath, dir, id); err != nil {
			return err
		}
		if _, err = gitIn(workspacePath, "worktree", "remove", "--force", c.Tree); err != nil {
			return err
		}
		return os.Remove(filepath.Join(dir, id+".json"))
	}
	tree, err := os.OpenRoot(c.Tree)
	if err != nil {
		return err
	}
	defer tree.Close()
	if args[0] == "diff" && len(args) == 2 {
		return c.diff(root, tree, state, out)
	}
	if args[0] != "apply" || len(args) != 3 {
		return usage
	}
	name := filepath.FromSlash(args[2])
	base := c.Base[name]
	current, _, err := tools.ReviewFile(root, state, name)
	if err != nil {
		return err
	}
	edited, data, err := tools.ReviewFile(tree, state, name)
	if err != nil {
		return err
	}
	if edited.Version != "" && current.Hash == edited.Hash && current.Mode == edited.Mode {
		_, err = fmt.Fprintf(out, "already matches %q\n", name)
		return err
	}
	if current != base {
		return errors.New("conflict: original file has changed")
	}
	if edited.Version == "" || edited.Hash == base.Hash || base.Version != "" && edited.Mode != base.Mode || base.Version == "" && edited.Mode != 0644 {
		return errors.New("requires a changed regular file without deletion or mode changes")
	}
	if err = confirm(fmt.Sprintf("Apply %q from %s (SHA256 %s)", name, id, edited.Hash)); err != nil {
		return err
	}
	return tools.ApplyReviewedFile(ctx, root, state, name, base.Version, data)
}
