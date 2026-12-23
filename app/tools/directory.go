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

func listChildren(ctx context.Context, root *os.Root, relative string, page pageRequest) Result {
	directoryFile, err := root.Open(relative)
	if err != nil {
		return Result{Err: fmt.Errorf("list directory: %w", err)}
	}
	defer directoryFile.Close()
	openedInfo, err := directoryFile.Stat()
	if err != nil {
		return Result{Err: fmt.Errorf("stat directory: %w", err)}
	}
	if !openedInfo.IsDir() {
		return Result{Err: errors.New("path is not a directory")}
	}
	var entries []fs.DirEntry
	scanLimited := false
	const dirReadBatchSize = 512
	for {
		if err := ctx.Err(); err != nil {
			return Result{Err: fmt.Errorf("glob stopped: %w", err)}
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
		return Result{Err: fmt.Errorf("glob stopped: %w", err)}
	}

	var output pageText
	start := min(page.offset, len(entries))
	end := min(start+page.limit, len(entries))
	nextOffset := start
	for index := start; index < end; index++ {
		if err := ctx.Err(); err != nil {
			return Result{Err: fmt.Errorf("glob stopped: %w", err)}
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
		return Result{Output: "Directory is empty.\n[end of results]"}
	}
	return Result{Output: output.String(pageFooter(nextOffset, more, scanLimited))}
}
