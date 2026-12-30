package commandlog

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestRetentionAcrossChunkAndRuneBoundaries(t *testing.T) {
	for _, unit := range []string{"x", "甲", "🌙"} {
		data := []byte("H" + strings.Repeat(unit, (2*Limit)/len(unit)+13) + "Z")
		for _, step := range []int{4003, Limit - 1, Limit, Limit + 1, len(data)} {
			var head, tail []byte
			for off := 0; off < len(data); off += step {
				end := min(off+step, len(data))
				head, tail = Append(head, tail, data[off:end])
				if !Valid(head, tail, int64(end)) || !bytes.Equal(head, data[:len(head)]) || !bytes.Equal(tail, data[end-len(tail):end]) {
					t.Fatalf("retained the wrong range at %d, step %d", end, step)
				}
				if end <= Limit && (len(head) != 0 || len(tail) != end) {
					t.Fatalf("lost bytes below limit at %d", end)
				}
				if end > Limit && (len(head) < headLimit-3 || len(head)+len(tail) < Limit-3 || !utf8.Valid(head) || !utf8.Valid(tail[:CompletePrefix(tail)])) {
					t.Fatalf("invalid cut at %d, step %d, sizes %d/%d", end, step, len(head), len(tail))
				}
			}
		}
	}
}

func TestSuffixStartPreservesInvalidBytes(t *testing.T) {
	for _, text := range []string{"é", "汉", "🌙"} {
		for i := 1; i < len(text); i++ {
			if got := SuffixStart([]byte(text+"abc"), i); got != len(text) {
				t.Fatalf("split %s at %d became %d", text, i, got)
			}
		}
	}
	for _, raw := range [][]byte{{0x80, 0xff, 'z'}, {0xe7, 0x80, 'a'}, {'x', 0x80, 'a'}} {
		for i := range raw {
			if got := SuffixStart(raw, i); got != i {
				t.Fatalf("dropped invalid bytes at %d: %x", i, raw)
			}
		}
	}
}

func TestStreamHasOneCollector(t *testing.T) {
	var seen int
	b := Buffer{OnOutput: func(data []byte) error { seen += len(data); return nil }}
	chunk := bytes.Repeat([]byte("a"), 4096)
	for range 300 {
		if n, err := b.Write(chunk); n != len(chunk) || err != nil {
			t.Fatal(n, err)
		}
	}
	if seen != 300*len(chunk) || len(b.head)+len(b.tail) != 0 {
		t.Fatal("stream was lost or captured twice")
	}
}

func BenchmarkAppendRollingLog(b *testing.B) {
	for _, n := range []int{256, 4096, 32768} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			chunk := bytes.Repeat([]byte("x"), n)
			var head, tail []byte
			tail = make([]byte, Limit)
			b.SetBytes(int64(n))
			for b.Loop() {
				head, tail = Append(head, tail, chunk)
			}
		})
	}
}
