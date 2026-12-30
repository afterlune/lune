// Package commandlog keeps a bounded, byte-addressed process log.
package commandlog

import (
	"fmt"
	"sync"
	"unicode/utf8"
)

const (
	Limit        = 1 << 20
	PreviewLimit = 8 << 10
	headLimit    = PreviewLimit / 2
)

// Until overflow the tail is the whole stream. After overflow the head
// starts at zero and the tail ends at the absolute process byte count.
// The caller owns the slices and serializes appends with snapshots.
func Append(head, tail, data []byte) ([]byte, []byte) {
	if len(data) <= Limit-len(head)-len(tail) {
		return head, append(tail, data...)
	}
	if len(head) == 0 {
		head = append([]byte(nil), tail[:min(len(tail), headLimit)]...)
		head = append(head, data[:headLimit-len(head)]...)
		head = head[:CompletePrefix(head)]
	}
	room := Limit - len(head)
	if len(data) >= room {
		data = data[len(data)-room:]
		tail = tail[:0]
	} else {
		n := room - len(data)
		// Slide the window. append copies only when spare capacity runs out.
		tail = tail[len(tail)-n:]
	}
	tail = append(tail, data...)
	// A cut through a rune belongs to the lost interval.
	for i := 1; i < utf8.UTFMax && !utf8.RuneStart(tail[0]); i++ {
		tail = tail[1:]
	}
	return head, tail
}

// CompletePrefix holds back a split rune. Invalid bytes still make progress.
func CompletePrefix(b []byte) int {
	for i := len(b) - 1; i >= 0 && len(b)-i < utf8.UTFMax; i-- {
		if utf8.RuneStart(b[i]) {
			if !utf8.FullRune(b[i:]) {
				return i
			}
			break
		}
	}
	return len(b)
}

// SuffixStart skips the remainder of a valid rune cut at start. Invalid
// bytes belong to the log and are preserved for cursor accounting.
func SuffixStart(data []byte, start int) int {
	if p := CompletePrefix(data[:start]); p < start {
		_, n := utf8.DecodeRune(data[p:])
		return max(start, p+n)
	}
	return start
}

// Valid checks the byte ranges before a worker or store record is trusted.
// A UTF-8 boundary can reduce either window by at most three bytes.
func Valid(head, tail []byte, end int64) bool {
	if len(head) == 0 {
		return int64(len(tail)) == min(end, Limit)
	}
	n := len(head) + len(tail)
	return end > Limit && len(head) <= headLimit && headLimit-len(head) < utf8.UTFMax &&
		n <= Limit && Limit-n < utf8.UTFMax
}

// Buffer serializes stdout and stderr. A streaming consumer owns retention.
// Without one, the buffer keeps a bounded standalone result.
type Buffer struct {
	OnOutput   func([]byte) error
	Cancel     func()
	err        error
	mu         sync.Mutex
	head, tail []byte
	end        int64
}

func (b *Buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return 0, b.err
	}
	if b.OnOutput != nil {
		if err := b.OnOutput(p); err != nil {
			b.err = err
			if b.Cancel != nil {
				b.Cancel()
			}
			return 0, err
		}
		return len(p), nil
	}
	b.head, b.tail = Append(b.head, b.tail, p)
	b.end += int64(len(p))
	return len(p), nil
}

func (b *Buffer) String() (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.head) == 0 {
		return string(b.tail), false
	}
	return fmt.Sprintf("%s\n[%d bytes not retained]\n%s", b.head, b.end-int64(len(b.head)+len(b.tail)), b.tail), true
}

func (b *Buffer) Err() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.err
}
