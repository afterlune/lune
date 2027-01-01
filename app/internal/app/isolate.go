package app

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	"github.com/afterlune/lune/app/adapters/storage/sqlite/session"
	"github.com/afterlune/lune/app/extensions/workspace"
	"github.com/afterlune/lune/app/extensions/workspacereview"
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
	return workspacereview.RunCheckoutGit(dir, args...)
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

func createCheckout(ctx context.Context, root *os.Root, state string) (string, error) {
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
		if err := ctx.Err(); err != nil {
			return "", err
		}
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

// A FileReview is a before/after pair bound to the exact versions inspected.
// A caller cannot supply replacement text. Publishing rereads both files.
type FileReview struct {
	Path, Kind, Before, After, Reason string
	Added, Removed                    int
	origin, tree                      tools.ReviewedFile
}

func (c checkout) names() ([]string, error) {
	files, err := projectFiles(c.Tree)
	if err != nil {
		return nil, err
	}
	for n := range c.Base {
		files = append(files, n)
	}
	slices.Sort(files)
	return slices.Compact(files), nil
}
func (c checkout) inspect(source, tree *os.Root, state, name string) (FileReview, error) {
	v := FileReview{Path: filepath.ToSlash(name)}
	base := c.Base[name]
	edited, data, err := tools.ReviewFile(tree, state, name)
	if err != nil {
		return v, err
	}
	current, original, err := tools.ReviewFile(source, state, name)
	if err != nil {
		return v, err
	}
	v.origin, v.tree = current, edited
	switch {
	case edited.Version != "" && current.Hash == edited.Hash && current.Mode == edited.Mode:
		v.Kind = "matched"
	case current != base:
		v.Kind = "conflict"
		v.Reason = "original file has changed"
	case edited.Version == "":
		v.Kind = "deleted"
		v.Reason = "deletion requires manual review"
	case base.Version != "" && edited.Mode != base.Mode || base.Version == "" && edited.Mode != 0644 && !(runtime.GOOS == "windows" && edited.Mode == 0666):
		v.Kind = "mode changed"
		v.Reason = "file mode requires manual review"
	case base.Version == "":
		v.Kind = "created"
	default:
		v.Kind = "modified"
	}
	if len(data) > taskdiff.MaxSourceBytes || len(original) > taskdiff.MaxSourceBytes || !utf8.Valid(data) || !utf8.Valid(original) || bytes.IndexByte(data, 0) >= 0 || bytes.IndexByte(original, 0) >= 0 {
		if v.Reason == "" {
			v.Reason = "no complete text preview"
		}
	} else {
		v.Before, v.After = string(original), string(data)
	}
	return v, nil
}

func (c checkout) changes(ctx context.Context, source, tree *os.Root, state string, visit func(FileReview) error) error {
	names, err := c.names()
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		v, err := c.inspect(source, tree, state, name)
		if err != nil {
			return err
		}
		base := c.Base[name]
		if v.tree.Hash == base.Hash && v.tree.Mode == base.Mode || v.Kind == "matched" {
			continue
		}
		if err := visit(v); err != nil {
			return err
		}
	}
	return nil
}
func (c checkout) diff(ctx context.Context, source, tree *os.Root, state string, out io.Writer) error {
	return c.changes(ctx, source, tree, state, func(v FileReview) error {
		fmt.Fprintf(out, "%s %q\n", v.Kind, v.Path)
		if v.Kind == "conflict" {
			return nil
		}
		if d := taskdiff.Preview(v.Path, v.Before, v.After); d != nil && v.Reason != "no complete text preview" {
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
		return nil
	})
}

func (c checkout) publish(ctx context.Context, source, tree *os.Root, state string, shown FileReview) error {
	name := filepath.FromSlash(shown.Path)
	now, err := c.inspect(source, tree, state, name)
	if err != nil {
		return err
	}
	if now.Kind == "matched" {
		return nil
	}
	if now.origin != shown.origin || now.tree != shown.tree || now.Kind != shown.Kind {
		return errors.New("file changed after review")
	}
	if now.Reason != "" || now.tree.Hash == c.Base[name].Hash {
		return errors.New("requires a changed regular file without deletion or mode changes")
	}
	return tools.ApplyReviewedFile(ctx, source, state, name, now.origin.Version, []byte(now.After))
}

func restoreReview(ctx context.Context, root *os.Root, state, id, execution, name string) (FileReview, error) {
	v := FileReview{Path: filepath.ToSlash(name), Kind: "restore"}
	e, err := session.ConfirmedChange(ctx, filepath.Join(state, sqlite.DatabaseFile), root.Name(), id, execution, v.Path)
	if err != nil {
		return v, err
	}
	current, data, err := tools.ReviewFile(root, state, name)
	if err != nil {
		return v, err
	}
	v.origin = current
	v.Before = string(data)
	v.After, err = e.Restore(v.Before, current.Version)
	v.Added, v.Removed = e.File.Removed, e.File.Added
	return v, err
}

func restoreFile(ctx context.Context, root *os.Root, state, id, execution string, shown FileReview) error {
	name := filepath.FromSlash(shown.Path)
	v, err := restoreReview(ctx, root, state, id, execution, name)
	if err != nil {
		return err
	}
	if v.origin != shown.origin || v.After != shown.After {
		return errors.New("file changed after review")
	}
	return tools.ApplyReviewedFile(ctx, root, state, name, v.origin.Version, []byte(v.After))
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
		path, err := createCheckout(ctx, root, dir)
		if err == nil {
			fmt.Fprintln(out, path)
		}
		return err
	case "restore":
		if len(args) != 4 {
			return usage
		}
		name := filepath.FromSlash(args[3])
		v, err := restoreReview(ctx, root, state, args[1], args[2], name)
		if err != nil {
			return err
		}
		if err = confirm(fmt.Sprintf("Restore %q to its exact pre-task contents", name)); err != nil {
			return err
		}
		return restoreFile(ctx, root, state, args[1], args[2], v)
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
		return discardCheckout(ctx, workspacePath, dir, id)
	}
	tree, err := os.OpenRoot(c.Tree)
	if err != nil {
		return err
	}
	defer tree.Close()
	if args[0] == "diff" && len(args) == 2 {
		return c.diff(ctx, root, tree, state, out)
	}
	if args[0] != "apply" || len(args) != 3 {
		return usage
	}
	name := filepath.FromSlash(args[2])
	v, err := c.inspect(root, tree, state, name)
	if err != nil {
		return err
	}
	if v.Kind == "matched" {
		_, err = fmt.Fprintf(out, "already matches %q\n", name)
		return err
	}
	if v.Reason != "" {
		return fmt.Errorf("%s: %s", v.Kind, v.Reason)
	}
	if err = confirm(fmt.Sprintf("Apply %q from %s (SHA256 %s)", name, id, v.tree.Hash)); err != nil {
		return err
	}
	return c.publish(ctx, root, tree, state, v)
}
