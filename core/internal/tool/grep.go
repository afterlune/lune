package tool

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/afterlune/lune/core/internal/model"
	publictool "github.com/afterlune/lune/core/tool"
)

const (
	grepSchema      = `{"type":"object","properties":{"pattern":{"type":"string","description":"Case-sensitive regular expression matched against each text line"},"path":{"type":"string","description":"Workspace-relative or absolute file or directory; defaults to the workspace root"},"offset":{"type":"integer","minimum":0,"description":"Zero-based match offset; defaults to 0"},"limit":{"type":"integer","minimum":1,"maximum":500,"description":"Maximum matches to return; defaults to 100"}},"required":["pattern"],"additionalProperties":false}`
	maxGrepLineSize = 1 << 20
)

// GrepTool searches text files line by line with a regular expression.
type GrepTool struct {
	Workspace string
	workspace *workspaceIdentity
}

func (GrepTool) Definition() model.FunctionTool {
	return optionalPathDefinition("grep", "Recursively search files with a case-sensitive regex; skips .git and .map. Use offset and limit to page.", grepSchema)
}

type grepArgs struct {
	Pattern string `json:"pattern"`
	Path    string `json:"path"`
	Offset  *int   `json:"offset"`
	Limit   *int   `json:"limit"`
}

func parseGrepArgs(raw json.RawMessage) (grepArgs, pageRequest, *regexp.Regexp, error) {
	var args grepArgs
	if err := decodeArguments(raw, &args); err != nil {
		return args, pageRequest{}, nil, fmt.Errorf("invalid grep arguments: %w", err)
	}
	page, err := parsePageRequest(args.Offset, args.Limit)
	if err != nil {
		return args, pageRequest{}, nil, fmt.Errorf("invalid grep pagination: %w", err)
	}
	if strings.TrimSpace(args.Pattern) == "" {
		return args, pageRequest{}, nil, errors.New("pattern must not be empty")
	}
	pattern, err := regexp.Compile(args.Pattern)
	if err != nil {
		return args, pageRequest{}, nil, fmt.Errorf("invalid grep pattern: %w", err)
	}
	return args, page, pattern, nil
}

func (t GrepTool) Run(ctx context.Context, raw json.RawMessage) Result {
	if err := ctx.Err(); err != nil {
		return Result{Err: fmt.Errorf("grep stopped: %w", err)}
	}
	args, page, pattern, err := parseGrepArgs(raw)
	if err != nil {
		return Result{Err: err}
	}
	workspaceRoot, closeWorkspace, err := workspaceRootForTool(t.Workspace, t.workspace)
	if err != nil {
		return Result{Err: err}
	}
	defer closeWorkspace()
	resolved, err := resolveToolPath(workspaceRoot.Name(), args.Path, pathEntry, true)
	if err != nil {
		return Result{Err: err}
	}
	planMode := restrictCredentialReads(ctx)
	var credMatcher sensitiveCredentialMatcher
	if planMode {
		credMatcher = newSensitiveCredentialMatcher()
		if matched, ok := credMatcher.Matches(resolved.absolute, true); ok {
			return Result{Err: fmt.Errorf("path %q is inside sensitive credential path %q and cannot be accessed with the current permissions", args.Path, matched)}
		}
	}
	root, closeRoot, rootRelative, err := openResolvedToolPath(ctx, workspaceRoot, resolved, publictool.PathRead)
	if err != nil {
		return Result{Err: err}
	}
	defer closeRoot()
	if resolved.internal && isInsideGitDirectory(workspaceRoot.Name(), resolved.absolute) || containsGitSegment(resolved.absolute) {
		return Result{Output: "Search skipped: .git is excluded."}
	}

	var output pageText
	matches := 0
	nextOffset := page.offset
	more := false
	scanLimited := false
	matchFile := func(relative string, info fs.FileInfo) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		if strings.HasSuffix(strings.ToLower(relative), ".map") {
			return nil
		}
		if planMode {
			absPath := filepath.Join(resolved.scope, filepath.FromSlash(relative))
			if _, ok := credMatcher.Matches(absPath, true); ok {
				return nil
			}
		}
		file, err := root.Open(relative)
		if err != nil {
			return err
		}
		openedInfo, err := file.Stat()
		if err != nil {
			file.Close()
			return err
		}
		if !openedInfo.Mode().IsRegular() {
			file.Close()
			return nil
		}
		err = grepFile(ctx, file, pattern, func(lineNumber int, line string) error {
			if matches == maxSearchMatches {
				scanLimited = true
				more = true
				return errStopWalk
			}
			index := matches
			if index < page.offset {
				matches++
				return nil
			}
			if index >= page.offset+page.limit {
				nextOffset = index
				more = true
				return errStopWalk
			}
			outputPath := filepath.ToSlash(relative)
			if !resolved.internal {
				outputPath = filepath.Join(resolved.scope, filepath.FromSlash(relative))
			}
			record := fmt.Sprintf("%s:%d:%s\n", outputPath, lineNumber, line)
			if !output.Add(record) {
				if output.Empty() && output.AddClipped(record, "\n[match line truncated]") {
					matches++
					nextOffset = matches
				} else {
					nextOffset = index
				}
				more = true
				return errStopWalk
			}
			matches++
			nextOffset = matches
			return nil
		})
		return err
	}

	if resolved.info == nil || !resolved.info.IsDir() {
		err = matchFile(rootRelative, resolved.info)
	} else {
		var skipSensitive func(string, fs.DirEntry) bool
		if planMode {
			skipSensitive = func(relative string, entry fs.DirEntry) bool {
				absPath := filepath.Join(resolved.scope, filepath.FromSlash(relative))
				_, matched := credMatcher.Matches(absPath, entry.Type()&os.ModeSymlink != 0)
				return matched
			}
		}
		err = walkWorkspaceFromFiltered(ctx, root.FS(), filepath.ToSlash(rootRelative), skipSensitive, func(relative string, entry fs.DirEntry) error {
			if entry.Type()&os.ModeSymlink != 0 || entry.IsDir() {
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			return matchFile(filepath.FromSlash(relative), info)
		})
	}
	if errors.Is(err, errStopWalk) {
		err = nil
	}
	if errors.Is(err, errWalkLimit) {
		scanLimited = true
		err = nil
	}
	if err != nil {
		return Result{Err: fmt.Errorf("search files: %w", err)}
	}
	if output.Empty() && matches == 0 && !scanLimited {
		return Result{Output: "No matches.\n[end of results]"}
	}
	if output.Empty() {
		return Result{Output: pageFooter(nextOffset, more, scanLimited)}
	}
	return Result{Output: output.String(pageFooter(nextOffset, more, scanLimited))}
}

func isInsideGitDirectory(root, candidate string) bool {
	relative, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	for _, segment := range strings.Split(filepath.ToSlash(relative), "/") {
		if segment == ".git" {
			return true
		}
	}
	return false
}

func containsGitSegment(candidate string) bool {
	for _, segment := range strings.Split(filepath.ToSlash(filepath.Clean(candidate)), "/") {
		if segment == ".git" {
			return true
		}
	}
	return false
}

func grepFile(ctx context.Context, file *os.File, expression *regexp.Regexp, visit func(int, string) error) error {
	defer file.Close()

	prefix := make([]byte, 8192)
	count, readErr := io.ReadFull(file, prefix)
	if bytes.IndexByte(prefix[:count], 0) >= 0 {
		return nil
	}
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return readErr
	}
	reader := bufio.NewReader(io.MultiReader(bytes.NewReader(prefix[:count]), file))
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), maxGrepLineSize)
	lineNumber := 0
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		lineNumber++
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if strings.IndexByte(line, 0) >= 0 {
			return nil
		}
		if !utf8.ValidString(line) || !expression.MatchString(line) {
			continue
		}
		if err := visit(lineNumber, line); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return fmt.Errorf("line exceeds %d bytes in %q", maxGrepLineSize, file.Name())
		}
		return err
	}
	return nil
}

func (GrepTool) InstructionDirectories(ctx context.Context, r *Registry, args json.RawMessage) ([]string, bool, error) {
	return grepInstructionDirectories(ctx, r, args)
}
