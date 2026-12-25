package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

const editFileSchema = `{"type":"object","properties":{"path":{"type":"string","description":"Workspace-relative or absolute file path"},"edits":{"type":"array","minItems":1,"items":{"type":"object","properties":{"old_text":{"type":"string"},"new_text":{"type":"string","description":"Replacement, empty to delete"}},"required":["old_text","new_text"],"additionalProperties":false}}},"required":["path","edits"],"additionalProperties":false}`

type textEdit struct {
	Old string  `json:"old_text"`
	New *string `json:"new_text"`
}

// EditFileTool applies disjoint replacements to one original file.
type EditFileTool struct {
	Workspace      string
	workspace      *workspaceIdentity
	StateDir       string
	ProtectedPaths []string
}

func (EditFileTool) Definition() model.FunctionTool {
	return functionDefinition("edit_file", "Apply non-overlapping edits together. Each old_text must be a unique exact text match in the original file. LF and CRLF are equivalent if no exact match exists.", editFileSchema)
}

func (t EditFileTool) Run(ctx context.Context, raw json.RawMessage) Result {
	if err := ctx.Err(); err != nil {
		return Result{Err: fmt.Errorf("edit stopped: %w", err)}
	}
	var args struct {
		Path  string     `json:"path"`
		Edits []textEdit `json:"edits"`
	}
	if err := decodeArguments(raw, &args); err != nil {
		return Result{Err: fmt.Errorf("invalid edit_file arguments: %w", err)}
	}
	if len(args.Edits) == 0 {
		return Result{Err: errors.New("edits must not be empty")}
	}
	for i, e := range args.Edits {
		if e.Old == "" || e.New == nil {
			return Result{Err: fmt.Errorf("edit %d requires non-empty old_text and a new_text string", i+1)}
		}
	}
	workspaceRoot, closeWorkspace, err := workspaceRootForTool(t.Workspace, t.workspace)
	if err != nil {
		return Result{Err: err}
	}
	defer closeWorkspace()
	resolved, err := resolveToolPath(workspaceRoot.Name(), args.Path, pathFile, true)
	if err != nil {
		return Result{Err: err}
	}
	protected := append(ResolveProtectedPaths(workspaceRoot.Name(), t.StateDir).FileWrite, t.ProtectedPaths...)
	if matched, ok := IsProtectedWriteTarget(resolved.absolute, protected); ok {
		return Result{Err: protectedWriteError(args.Path, matched)}
	}
	root, closeRoot, relative, err := openResolvedToolPath(ctx, workspaceRoot, resolved, publictool.PathReadWrite)
	if err != nil {
		return Result{Err: err}
	}
	defer closeRoot()
	m, err := beginMutation(ctx, root, relative, resolved.absolute, t.StateDir, partialEdit)
	if err != nil {
		return Result{Err: fmt.Errorf("prepare %q: %w", args.Path, err)}
	}
	defer m.close()
	file, info := m.original, m.info
	if file == nil {
		return Result{Err: errFileConflict}
	}
	changes, err := locateEdits(ctx, file, info.Size(), args.Edits)
	if err != nil {
		return Result{Err: fmt.Errorf("edit %q: %w", args.Path, err)}
	}
	var before, after bytes.Buffer
	total := info.Size()
	for _, c := range changes {
		total += int64(len(c.text)) - c.size
	}
	preview := info.Size() <= maxDiffSourceBytes && total <= maxDiffSourceBytes
	err = m.replace(ctx, func(dst io.Writer) error {
		var src io.Reader = checkedReader{ctx, file}
		if preview {
			src = io.TeeReader(src, &before)
			dst = io.MultiWriter(dst, &after)
		}
		var pos int64
		for _, c := range changes {
			if err := ctx.Err(); err != nil {
				return err
			}
			if _, err := io.CopyN(dst, src, c.start-pos); err != nil {
				return err
			}
			if _, err := io.CopyN(io.Discard, src, c.size); err != nil {
				return err
			}
			if err := writeContextString(ctx, dst, c.text); err != nil {
				return err
			}
			pos = c.start + c.size
		}
		if _, err := io.CopyN(dst, src, info.Size()-pos); err != nil {
			return err
		}
		m.close()
		return nil
	})
	if err != nil {
		return Result{Err: fmt.Errorf("edit %q: %w", args.Path, err)}
	}
	result := Result{Private: m.receipt(ctx), Output: fmt.Sprintf("Updated %s", args.Path)}
	old, next := before.String(), after.String()
	m.report(ctx, resolved, old, next, preview)
	if preview {
		result.Details = fileChange(resolved.absolute, old, next)
	}
	return result
}

type replacement struct {
	index       int
	start, size int64
	text        string
}
type editMatches struct {
	normalized        []byte
	exact, equivalent int
	match             replacement
	unchanged         bool
}

// Windows overlap by the largest possible CRLF expansion. Count only starts
// in the current stride, including overlapping occurrences of the same text.
func locateEdits(ctx context.Context, file *os.File, size int64, edits []textEdit) ([]replacement, error) {
	matches := make([]editMatches, len(edits))
	stride := 64 << 10
	for i, e := range edits {
		matches[i].normalized = []byte(strings.ReplaceAll(e.Old, "\r\n", "\n"))
		stride = max(stride, 2*len(matches[i].normalized)+2)
	}
	buf := make([]byte, min(size, int64(2*stride)))
	var offsets []int
	var normalized []byte
	var lastEOL string
	for base := int64(0); base < size; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		raw := buf[:min(int64(len(buf)), size-base)]
		if _, err := file.ReadAt(raw, base); err != nil {
			return nil, err
		}
		if base == 0 && bytes.HasPrefix(raw, []byte("\xef\xbb\xbf")) {
			base += 3
			raw = raw[3:]
		}
		advance := min(stride, len(raw))
		if advance < len(raw) && raw[advance-1] == '\r' && raw[advance] == '\n' {
			advance--
		}
		text := raw
		offsets = offsets[:0]
		if bytes.Contains(raw, []byte("\r\n")) {
			if normalized == nil {
				normalized = make([]byte, 0, len(buf))
				offsets = make([]int, 0, len(buf)+1)
			}
			text = normalized[:0]
			for i := 0; i < len(raw); i++ {
				offsets = append(offsets, i)
				if raw[i] == '\r' && i+1 < len(raw) && raw[i+1] == '\n' {
					i++
				}
				text = append(text, raw[i])
			}
			offsets = append(offsets, len(raw))
		}
		original := func(i int) int {
			if len(offsets) > 0 {
				return offsets[i]
			}
			return i
		}
		for i, e := range edits {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			m := &matches[i]
			for pos := 0; pos < len(text); {
				j := bytes.Index(text[pos:], m.normalized)
				if j < 0 {
					break
				}
				j += pos
				start := original(j)
				if start >= advance {
					break
				}
				end := original(j + len(m.normalized))
				pos = j + 1
				same := string(raw[start:end]) == e.Old
				m.equivalent++
				if same {
					m.exact++
				}
				if m.exact > 1 {
					return nil, fmt.Errorf("edit %d: old_text occurs at least twice", i+1)
				}
				if !same && (m.exact > 0 || m.equivalent > 1) {
					continue
				}
				next := strings.ReplaceAll(*e.New, "\r\n", "\n")
				if strings.Contains(next, "\n") && lineEnding(raw, start, lastEOL) == "\r\n" {
					next = strings.ReplaceAll(next, "\n", "\r\n")
				}
				m.match = replacement{index: i + 1, start: base + int64(start), size: int64(end - start), text: next}
				m.unchanged = string(raw[start:end]) == next
			}
		}
		lastEOL = lineEnding(raw[:advance], advance, lastEOL)
		base += int64(advance)
	}
	out := make([]replacement, len(matches))
	for i, m := range matches {
		if m.exact == 0 && m.equivalent != 1 {
			return nil, fmt.Errorf("edit %d: old_text must occur exactly once, found %d matches", i+1, m.equivalent)
		}
		if m.unchanged {
			return nil, fmt.Errorf("edit %d would not change the file", i+1)
		}
		out[i] = m.match
	}
	sort.Slice(out, func(i, j int) bool { return out[i].start < out[j].start })
	for i := 1; i < len(out); i++ {
		p := out[i-1]
		if out[i].start < p.start+p.size {
			return nil, fmt.Errorf("edits %d and %d overlap", p.index, out[i].index)
		}
	}
	return out, nil
}

func lineEnding(raw []byte, start int, fallback string) string {
	at := bytes.IndexByte(raw[start:], '\n')
	if at >= 0 {
		at += start
	} else {
		at = bytes.LastIndexByte(raw[:start], '\n')
	}
	if at < 0 {
		return fallback
	}
	if at > 0 && raw[at-1] == '\r' {
		return "\r\n"
	}
	return "\n"
}

func (EditFileTool) InstructionDirectories(ctx context.Context, r *Toolset, args json.RawMessage) ([]string, bool, error) {
	return fileInstructionDirectoriesForPath(ctx, r, args, pathFile, true)
}
