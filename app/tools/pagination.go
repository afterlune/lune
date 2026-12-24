package tools

import (
	"strings"
	"unicode/utf8"
)

const (
	maxDirectoryEntries = 10_000
	maxToolRunes        = 20_000
	maxReadLineBytes    = 1 << 20
	maxPageSize         = 500
	pageFooterRoom      = 128
)

type pageText struct {
	builder strings.Builder
	runes   int
}

func (p *pageText) Add(record string) bool {
	count := utf8.RuneCountInString(record)
	if p.runes+count > maxToolRunes-pageFooterRoom {
		return false
	}
	p.builder.WriteString(record)
	p.runes += count
	return true
}

// AddClipped adds a bounded preview of a single oversized record. It returns
// false when there is not enough room for even a useful preview.
func (p *pageText) AddClipped(record, marker string) bool {
	remaining := maxToolRunes - pageFooterRoom - p.runes
	markerRunes := utf8.RuneCountInString(marker)
	if remaining <= markerRunes+1 {
		return false
	}
	prefix := clipRunes(record, remaining-markerRunes)
	p.builder.WriteString(prefix)
	p.builder.WriteString(marker)
	p.runes += utf8.RuneCountInString(prefix) + markerRunes
	return true
}

func (p *pageText) Empty() bool { return p.builder.Len() == 0 }

func (p *pageText) String(footer string) string {
	if p.builder.Len() == 0 {
		return footer
	}
	return p.builder.String() + "\n" + footer
}

func clipRunes(value string, maximum int) string {
	if maximum <= 0 {
		return ""
	}
	count := 0
	for index := range value {
		if count == maximum {
			return value[:index]
		}
		count++
	}
	return value
}
