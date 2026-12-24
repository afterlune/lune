package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

const (
	globSchema = `{"type":"object","properties":{"pattern":{"type":["string","null"],"description":"Relative glob pattern. Omit or pass null for direct children only."},"path":{"type":"string","description":"Workspace-relative or absolute directory to search; defaults to the workspace root"},"offset":{"type":["integer","null"],"minimum":0,"description":"Zero-based match offset; defaults to 0"},"limit":{"type":["integer","null"],"minimum":1,"maximum":500,"description":"Maximum matches to return; defaults to 100"}},"additionalProperties":false}`
)

// GlobTool lists direct children or matches paths under a directory.
type GlobTool struct {
	Workspace string
	workspace *workspaceIdentity
}

func (GlobTool) Definition() model.FunctionTool {
	return optionalPathDefinition("glob", "List sorted direct children of a workspace or absolute directory when pattern is omitted or null. Otherwise find matching paths; ** matches recursively. Use offset and limit to page.", globSchema)
}

type globArgs struct {
	Pattern *string `json:"pattern"`
	Path    string  `json:"path"`
	Offset  *int    `json:"offset"`
	Limit   *int    `json:"limit"`
}

func parseGlobArgs(raw json.RawMessage) (globArgs, pageRequest, []string, error) {
	var args globArgs
	if err := decodeArguments(raw, &args); err != nil {
		return args, pageRequest{}, nil, fmt.Errorf("invalid glob arguments: %w", err)
	}
	page, err := parsePageRequest(args.Offset, args.Limit)
	if err != nil {
		return args, pageRequest{}, nil, fmt.Errorf("invalid glob pagination: %w", err)
	}
	if args.Pattern == nil {
		return args, page, nil, nil
	}
	pattern, err := parseGlobPattern(*args.Pattern)
	if err != nil {
		return args, pageRequest{}, nil, err
	}
	return args, page, pattern, nil
}

func (t GlobTool) Run(ctx context.Context, raw json.RawMessage) Result {
	if err := ctx.Err(); err != nil {
		return Result{Err: fmt.Errorf("glob stopped: %w", err)}
	}
	args, page, pattern, err := parseGlobArgs(raw)
	if err != nil {
		return Result{Err: err}
	}

	workspaceRoot, closeWorkspace, err := workspaceRootForTool(t.Workspace, t.workspace)
	if err != nil {
		return Result{Err: err}
	}
	defer closeWorkspace()
	resolved, err := resolveToolPath(workspaceRoot.Name(), args.Path, pathDirectory, true)
	if err != nil {
		return Result{Err: err}
	}
	root, closeRoot, baseRelative, err := openResolvedToolPath(ctx, workspaceRoot, resolved, publictool.PathRead)
	if err != nil {
		return Result{Err: err}
	}
	defer closeRoot()
	if pattern == nil {
		return listChildren(ctx, root, baseRelative, page)
	}
	externalBase := ""
	if !resolved.internal {
		externalBase = resolved.absolute
	}
	result, _ := scanGlobPage(ctx, root.FS(), filepath.ToSlash(baseRelative), externalBase, pattern, page, nil)
	return result
}

// scanGlobPage reports only records included in the requested page to onMatch.
// The tool can return a partial page, but instruction lookup must fail closed
// when the walk budget prevented a complete scan.
func scanGlobPage(ctx context.Context, filesystem fs.FS, baseWalk, externalBase string, pattern []string, page pageRequest, onMatch func(string, fs.DirEntry)) (Result, bool) {
	matcher := newGlobMatcher(pattern)
	if baseWalk == "" {
		baseWalk = "."
	}

	var output pageText
	matches := 0
	nextOffset := page.offset
	more := false
	scanLimited := false

	err := walkWorkspaceFrom(ctx, filesystem, baseWalk, func(name string, entry fs.DirEntry) error {
		if name == baseWalk {
			return nil
		}
		relativeToBase := strings.TrimPrefix(name, baseWalk+"/")
		matched := matcher.matches(relativeToBase)
		var after error
		// Only an unfinished pattern can match a descendant.
		if entry.IsDir() && !slices.Contains(matcher.current[:len(pattern)], true) {
			after = fs.SkipDir
		}
		if !matched {
			return after
		}
		if matches == maxSearchMatches {
			scanLimited = true
			more = true
			return errStopWalk
		}
		index := matches
		if index < page.offset {
			matches++
			return after
		}
		if index >= page.offset+page.limit {
			nextOffset = index
			more = true
			return errStopWalk
		}
		outputName := name
		if externalBase != "" {
			outputName = filepath.Join(externalBase, filepath.FromSlash(relativeToBase))
		}
		record := fmt.Sprintf("%s\t%s\n", entryKind(entry), outputName)
		if !output.Add(record) {
			more = true
			if !output.Empty() || !output.AddClipped(record, "\n[match truncated]") {
				nextOffset = index
				return errStopWalk
			}
			after = errStopWalk
		}
		if onMatch != nil {
			onMatch(name, entry)
		}
		matches++
		nextOffset = matches
		return after
	})
	if errors.Is(err, errStopWalk) {
		err = nil
	}
	if errors.Is(err, errWalkLimit) {
		scanLimited = true
		err = nil
	}
	if err != nil {
		return Result{Err: err}, scanLimited
	}
	if output.Empty() && matches == 0 && !scanLimited {
		return Result{Output: "No matches.\n[end of results]"}, scanLimited
	}
	if output.Empty() {
		return Result{Output: pageFooter(nextOffset, more, scanLimited)}, scanLimited
	}
	return Result{Output: output.String(pageFooter(nextOffset, more, scanLimited))}, scanLimited
}

func parseGlobPattern(raw string) ([]string, error) {
	pattern := strings.TrimSpace(strings.ReplaceAll(raw, `\`, "/"))
	if pattern == "" {
		return nil, errors.New("pattern must not be empty")
	}
	if strings.HasPrefix(pattern, "/") || filepath.IsAbs(filepath.FromSlash(pattern)) {
		return nil, errors.New("glob pattern must be relative to the workspace")
	}
	segments := strings.Split(pattern, "/")
	for _, segment := range segments {
		if segment == ".." {
			return nil, errors.New("glob pattern escapes the workspace")
		}
		if segment == "**" {
			continue
		}
		if _, err := path.Match(segment, ""); err != nil {
			return nil, fmt.Errorf("invalid glob pattern: %w", err)
		}
	}
	return segments, nil
}

type globMatcher struct {
	pattern []string
	current []bool
	next    []bool
}

func newGlobMatcher(pattern []string) globMatcher {
	return globMatcher{
		pattern: pattern,
		current: make([]bool, len(pattern)+1),
		next:    make([]bool, len(pattern)+1),
	}
}

// matches evaluates ** with reusable dynamic-programming buffers. The matcher
// is local to one tool call, so no synchronization or per-entry allocations are needed.
func (matcher *globMatcher) matches(name string) bool {
	clear(matcher.current)
	clear(matcher.next)
	matcher.current[0] = true
	matcher.expandDoubleStars(matcher.current)

	for {
		separator := strings.IndexByte(name, '/')
		segment := name
		if separator >= 0 {
			segment = name[:separator]
			name = name[separator+1:]
		}
		clear(matcher.next)
		for index, pattern := range matcher.pattern {
			if !matcher.current[index] {
				continue
			}
			if pattern == "**" {
				matcher.next[index] = true
				continue
			}
			if matched, _ := path.Match(pattern, segment); matched {
				matcher.next[index+1] = true
			}
		}
		matcher.expandDoubleStars(matcher.next)
		matcher.current, matcher.next = matcher.next, matcher.current
		if separator < 0 {
			break
		}
	}
	return matcher.current[len(matcher.pattern)]
}

func (matcher *globMatcher) expandDoubleStars(states []bool) {
	for index, pattern := range matcher.pattern {
		if states[index] && pattern == "**" {
			states[index+1] = true
		}
	}
}

func (GlobTool) InstructionDirectories(ctx context.Context, r *Toolset, args json.RawMessage) ([]string, bool, error) {
	return globInstructionDirectories(ctx, r, args)
}
