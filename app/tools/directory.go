package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sort"
)

func entryKind(entry fs.DirEntry) string {
	if entry.Type()&os.ModeSymlink != 0 {
		return "symlink"
	}
	if entry.IsDir() {
		return "directory"
	}
	if entry.Type() == 0 || entry.Type().IsRegular() {
		return "file"
	}
	return "other"
}

func listChildren(ctx context.Context, directoryFile *os.File, startLine, limit int) Result {
	var entries []fs.DirEntry
	scanLimited := false
	const dirReadBatchSize = 512
	for {
		if err := ctx.Err(); err != nil {
			return Result{Err: fmt.Errorf("directory read stopped: %w", err)}
		}
		batch, readErr := directoryFile.ReadDir(dirReadBatchSize)
		for _, entry := range batch {
			if len(entries) >= maxDirectoryEntries {
				scanLimited = true
				break
			}
			entries = append(entries, entry)
		}
		if scanLimited || errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return Result{Err: fmt.Errorf("list directory: %w", readErr)}
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	if err := ctx.Err(); err != nil {
		return Result{Err: fmt.Errorf("directory read stopped: %w", err)}
	}

	var output pageText
	start := min(startLine-1, len(entries))
	end := min(start+limit, len(entries))
	nextOffset := start
	for index := start; index < end; index++ {
		if err := ctx.Err(); err != nil {
			return Result{Err: fmt.Errorf("directory read stopped: %w", err)}
		}
		record := fmt.Sprintf("%s\t%s\n", entryKind(entries[index]), entries[index].Name())
		if !output.Add(record) {
			if output.Empty() && output.AddClipped(record, "\n[entry truncated]") {
				nextOffset = index + 1
			} else {
				nextOffset = index
			}
			break
		}
		nextOffset = index + 1
	}
	more := nextOffset < len(entries)
	if output.Empty() && len(entries) == 0 {
		output.Add("Directory is empty.\n")
	}
	footer := fmt.Sprintf("[next_start_line=%d; more=%t; scan_limited=%t; directory=true]", nextOffset+1, more, scanLimited)
	return Result{Output: output.String(footer)}
}
