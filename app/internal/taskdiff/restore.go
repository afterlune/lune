package taskdiff

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
)

// Restore reconstructs an exact preimage from a complete change preview.
// Terminal cleanup discards raw baselines, so even newline choices must be
// verified against the recorded hash. Never guess when the evidence is partial.
func (e Entry) Restore(current, version string) (string, error) {
	f := e.File
	invalid := errors.New("file has changed or has no verifiable preimage")
	if version == "" || version != e.LastVersion || f.Kind != "modified" || f.Omitted != "" || f.Truncated || len(current) > MaxSourceBytes || fmt.Sprintf("%x", sha256.Sum256([]byte(current))) != f.AfterHash {
		return "", invalid
	}
	lines := strings.SplitAfter(current, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	var kept []string
	removed := map[int]string{}
	added := map[int]bool{}
	for _, line := range f.Lines {
		switch line.Kind {
		case "removed":
			removed[line.OldLine] = line.Text
		case "added":
			added[line.NewLine] = true
		}
	}
	for i, v := range lines {
		if !added[i+1] {
			kept = append(kept, v)
		}
	}
	count := len(kept) + len(removed)
	for _, newline := range []string{"\n", "\r\n"} {
		for _, trailing := range []bool{true, false} {
			var before strings.Builder
			n := 0
			for i := 1; i <= count; i++ {
				if text, ok := removed[i]; ok {
					before.WriteString(text)
					if trailing || i != count {
						before.WriteString(newline)
					}
				} else {
					if n >= len(kept) {
						return "", invalid
					}
					before.WriteString(kept[n])
					n++
				}
			}
			if fmt.Sprintf("%x", sha256.Sum256([]byte(before.String()))) == f.BeforeHash {
				return before.String(), nil
			}
		}
	}
	return "", invalid
}
