package tools

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"github.com/afterlune/lune"
	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

const readFileSchema = `{"type":"object","properties":{"path":{"type":"string","description":"Workspace-relative or absolute file or directory path"},"start_line":{"type":["integer","null"],"minimum":1,"description":"One-based first line or directory entry to read; defaults to 1"},"limit":{"type":["integer","null"],"minimum":1,"maximum":500,"description":"Maximum lines or entries to return; defaults to 200"}},"required":["path","start_line","limit"],"additionalProperties":false}`

// ReadFileTool reads paginated text, directory entries or one bounded media file.
type ReadFileTool struct {
	Workspace     string
	workspace     *workspaceIdentity
	mediaMaxBytes *atomic.Int64
}

func (ReadFileTool) Definition() model.FunctionTool {
	return functionDefinition("read_file", "Read a workspace or absolute file or directory. Directories list sorted direct children only, paged with start_line and limit. Text supports a line range and returns line numbers and the next start_line when more content remains. For images (PNG, JPEG, WebP), audio (MP3, WAV; Gemini also FLAC, OGG, AAC, AIFF) or video (MP4, WebM, MOV), leave start_line and limit null. Media requires model support.", readFileSchema)
}

type readFileArgs struct {
	Path      string `json:"path"`
	StartLine *int   `json:"start_line"`
	Limit     *int   `json:"limit"`
}

func parseReadFileArgs(raw json.RawMessage) (readFileArgs, int, int, error) {
	var args readFileArgs
	if err := decodeArguments(raw, &args); err != nil {
		return args, 0, 0, fmt.Errorf("invalid read_file arguments: %w", explainReadFileArgumentError(err))
	}
	if strings.TrimSpace(args.Path) == "" {
		return args, 0, 0, errors.New("path must not be empty")
	}
	startLine := 1
	if args.StartLine != nil {
		if *args.StartLine < 1 {
			return args, 0, 0, errors.New("start_line must be 1 or greater")
		}
		startLine = *args.StartLine
	}
	lineLimit := 200
	if args.Limit != nil {
		if *args.Limit < 1 || *args.Limit > maxPageSize {
			return args, 0, 0, errors.New("limit must be between 1 and 500")
		}
		lineLimit = *args.Limit
	}
	return args, startLine, lineLimit, nil
}

func (t ReadFileTool) Run(ctx context.Context, raw json.RawMessage) Result {
	if err := ctx.Err(); err != nil {
		return Result{Err: fmt.Errorf("read stopped: %w", err)}
	}
	args, startLine, lineLimit, err := parseReadFileArgs(raw)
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
	root, closeRoot, relative, err := openResolvedToolPath(ctx, workspaceRoot, resolved, publictool.PathRead)
	if err != nil {
		return Result{Err: err}
	}
	defer closeRoot()
	file, err := root.Open(relative)
	if err != nil {
		return Result{Err: fmt.Errorf("read %q: %w", args.Path, err)}
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return Result{Err: fmt.Errorf("stat %q: %w", args.Path, err)}
	}
	if info.IsDir() {
		return listChildren(ctx, file, startLine, lineLimit)
	}
	if !info.Mode().IsRegular() {
		return Result{Err: fmt.Errorf("path %q does not refer to a regular file", args.Path)}
	}

	digest := sha256.New()
	var source io.Reader = file
	if startLine == 1 {
		source = io.TeeReader(source, digest)
	}
	reader := bufio.NewReaderSize(source, 64*1024)
	// Peek on the authorized descriptor so detection cannot race a second open.
	header, err := reader.Peek(512)
	if err != nil && err != io.EOF {
		return Result{Err: fmt.Errorf("inspect file: %w", err)}
	}
	mime := mediaMIME(header)
	if len(header) >= 4 && bytes.HasPrefix(header, []byte("ID3")) && header[3] >= 2 && header[3] <= 4 {
		// ID3 tags can exceed the sniff window. ReadAt leaves the buffered stream intact.
		mime = taggedAudioMIME(file, header)
		if mime == "" {
			return Result{Err: fmt.Errorf("invalid or unsupported tagged audio (%d bytes); use command to inspect it", info.Size())}
		}
	}
	if mime != "" {
		return t.readMedia(ctx, reader, args.Path, info.Size(), mime, args)
	}
	// net/http identifies any ID3 prefix as MP3, even in plain text.
	typ := http.DetectContentType(bytes.TrimPrefix(header, []byte("ID3")))
	if !strings.HasPrefix(typ, "text/") && !strings.HasPrefix(typ, "application/xml") || bytes.IndexByte(header, 0) >= 0 {
		return Result{Err: fmt.Errorf("unsupported binary file (%s, %d bytes); use command to inspect or convert it", typ, info.Size())}
	}
	if found, err := skipFileLines(ctx, reader, startLine-1); err != nil {
		return Result{Err: fmt.Errorf("read %q: %w", args.Path, err)}
	} else if !found {
		return Result{Output: fmt.Sprintf("No lines at or after start_line=%d.\n[end of file]", startLine)}
	}
	lineNumber := startLine

	var output pageText
	emitted := 0
	nextLine := startLine
	more := false
	lineTruncated := false
	complete := startLine == 1
	for emitted < lineLimit {
		if err := ctx.Err(); err != nil {
			return Result{Err: fmt.Errorf("read stopped: %w", err)}
		}
		line, truncated, found, newline, err := readBoundedLine(ctx, reader, maxReadLineBytes)
		if err != nil {
			return Result{Err: fmt.Errorf("read %q: %w", args.Path, err)}
		}
		if !found {
			break
		}
		complete = complete && utf8.Valid(line) && bytes.IndexByte(line, 0) < 0
		lineText := string(line)
		if newline {
			lineText = strings.TrimSuffix(lineText, "\r")
		}
		lineText = strings.ToValidUTF8(lineText, "�")
		record := fmt.Sprintf("%d | %s\n", lineNumber, lineText)
		if output.Add(record) {
			emitted++
			nextLine = lineNumber + 1
			lineNumber++
			if truncated {
				lineTruncated = true
			}
			continue
		}
		if output.Empty() {
			marker := "\n[line truncated; remainder omitted]"
			if truncated {
				marker = "\n[line exceeds 1 MiB; remainder omitted]"
			}
			if output.AddClipped(record, marker) {
				emitted++
				nextLine = lineNumber + 1
				lineNumber++
				lineTruncated = true
				continue
			}
		}
		more = true
		break
	}
	if !more && emitted == lineLimit {
		_, _, more, _, err = readBoundedLine(ctx, reader, 0)
		if err != nil {
			return Result{Err: fmt.Errorf("read %q: %w", args.Path, err)}
		}
	}
	footer := fmt.Sprintf("[next_start_line=%d; more=%t; line_truncated=%t]", nextLine, more, lineTruncated)
	if emitted == 0 {
		footer = fmt.Sprintf("No lines at or after start_line=%d.\n[end of file]", startLine)
	}
	result := Result{Output: output.String(footer)}
	if complete && !more && !lineTruncated {
		end, err := file.Stat()
		if err != nil {
			return Result{Err: err}
		}
		current, err := root.Lstat(relative)
		if err != nil || !os.SameFile(info, current) || fileStamp(resolved.absolute, info) != fileStamp(resolved.absolute, end) {
			return Result{Err: errFileConflict}
		}
		stamp := lune.PrivateReceipt{Key: revisionKey(ctx, resolved.absolute), Value: fileRevision(resolved.absolute, info, digest.Sum(nil))}
		result.Private = stamp.AfterText(result.Output)
	}
	return result
}

// skipFileLines advances to the requested line by scanning buffered chunks,
// avoiding per-line allocations when a caller requests a deep page.
func skipFileLines(ctx context.Context, reader *bufio.Reader, lines int) (bool, error) {
	for lines > 0 {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		chunk, err := reader.Peek(reader.Size())
		if len(chunk) == 0 {
			if err != nil && !errors.Is(err, io.EOF) {
				return false, err
			}
			return false, nil
		}
		consumed := 0
		for lines > 0 {
			newline := bytes.IndexByte(chunk[consumed:], '\n')
			if newline < 0 {
				break
			}
			consumed += newline + 1
			lines--
		}
		if consumed > 0 {
			if _, discardErr := reader.Discard(consumed); discardErr != nil {
				return false, discardErr
			}
			if lines == 0 {
				return true, nil
			}
			continue
		}
		if _, discardErr := reader.Discard(len(chunk)); discardErr != nil {
			return false, discardErr
		}
	}
	return true, nil
}

func explainReadFileArgumentError(err error) error {
	const unknownFieldPrefix = "json: unknown field "
	message := err.Error()
	if !strings.HasPrefix(message, unknownFieldPrefix) {
		return err
	}
	field := strings.Trim(strings.TrimPrefix(message, unknownFieldPrefix), `"`)
	if field == "limit_number" {
		return fmt.Errorf("unknown field %q; use \"limit\" for the maximum number of lines; accepted fields are \"path\", \"start_line\", and \"limit\"", field)
	}
	return fmt.Errorf("unknown field %q; accepted fields are \"path\", \"start_line\", and \"limit\"", field)
}

func readBoundedLine(ctx context.Context, reader *bufio.Reader, maximum int) ([]byte, bool, bool, bool, error) {
	line := make([]byte, 0, min(maximum, 4096))
	truncated := false
	for {
		if err := ctx.Err(); err != nil {
			return nil, false, false, false, err
		}
		fragment, err := reader.ReadSlice('\n')
		contentLength := len(fragment)
		if contentLength > 0 && fragment[contentLength-1] == '\n' {
			contentLength--
		}
		if !truncated && contentLength > 0 {
			remaining := maximum - len(line)
			if remaining < 0 {
				remaining = 0
			}
			if contentLength > remaining {
				line = append(line, fragment[:remaining]...)
				truncated = true
			} else {
				line = append(line, fragment[:contentLength]...)
			}
		}
		switch {
		case err == nil:
			return line, truncated, true, true, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			if len(fragment) > 0 || len(line) > 0 || truncated {
				return line, truncated, true, false, nil
			}
			return nil, false, false, false, nil
		default:
			return nil, false, false, false, err
		}
	}
}

func (ReadFileTool) InstructionDirectories(ctx context.Context, r *Toolset, args json.RawMessage) ([]string, bool, error) {
	return fileInstructionDirectoriesForPath(ctx, r, args, pathEntry, true)
}
