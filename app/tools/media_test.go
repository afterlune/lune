package tools

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/afterlune/lune/app/internal/host/model"
)

func TestNativeMediaReads(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "sample.txt")
	var limit atomic.Int64
	tool := ReadFileTool{Workspace: dir, mediaMaxBytes: &limit}
	args := json.RawMessage(`{"path":"sample.txt","start_line":null,"limit":null}`)
	ctx := model.WithMediaSupport(t.Context(), model.MediaSupport{Audio: true, ExtendedAudio: true, Video: true})
	mp3 := "\xff\xfb\x90\x64" + strings.Repeat("\x00", 413)
	for _, tc := range []struct{ format, data string }{
		{"mp3", mp3}, {"mp3", "ID3\x04\x00\x00\x00\x00\x04\x00" + strings.Repeat("\x00", 512) + mp3},
		{"aac", "\xff\xf1\x50\x80\x01\x1f\xfc\x00"},
		{"wav", "RIFF\x26\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x40\x1f\x00\x00\x80\x3e\x00\x00\x02\x00\x10\x00data\x02\x00\x00\x00\x00\x00"},
		{"flac", "fLaC\x80\x00\x00\x22" + strings.Repeat("\x00", 35)},
		{"aiff", "FORM\x00\x00\x00\x2eAIFFCOMM" + strings.Repeat("\x00", 34) + "SSND"},
		{"ogg", "OggS" + strings.Repeat("\x00", 22) + "\x01\x08OpusHead"},
		{"webm", "\x1a\x45\xdf\xa3\x87\x42\x82\x84webm\x18\x53\x80\x67"},
		{"mp4", "\x00\x00\x00\x10ftypisom0000moovmdat"},
		{"mov", "\x00\x00\x00\x10ftypqt  0000moovmdat"},
	} {
		t.Run(tc.format, func(t *testing.T) {
			if err := os.WriteFile(file, []byte(tc.data), 0600); err != nil {
				t.Fatal(err)
			}
			limit.Store(int64(len(tc.data)))
			res := tool.Run(ctx, args)
			if res.Err != nil || res.ModelOutput == nil || len(res.ModelOutput.Parts) != 2 {
				t.Fatalf("media result: %+v", res)
			}
			var data, format string
			switch p := res.ModelOutput.Parts[1].(type) {
			case model.InputAudio:
				data, format = p.Data, p.Format
			case model.InputVideo:
				data, format = p.Data, p.Format
			default:
				t.Fatalf("unexpected part %T", p)
			}
			if data != base64.StdEncoding.EncodeToString([]byte(tc.data)) || format != tc.format {
				t.Fatal("wrong format or bytes")
			}
			for _, fail := range []Result{tool.Run(t.Context(), args), tool.Run(ctx, json.RawMessage(`{"path":"sample.txt","limit":1}`))} {
				if fail.Err == nil || fail.ModelOutput != nil || !strings.Contains(fail.Err.Error(), "bytes") {
					t.Fatalf("expected metadata in error: %+v", fail)
				}
			}
			if tc.format == "flac" && tool.Run(model.WithMediaSupport(t.Context(), model.MediaSupport{Audio: true}), args).Err == nil {
				t.Fatal("allowed unsupported format")
			}
			limit.Add(-1)
			if fail := tool.Run(ctx, args); fail.Err == nil || !strings.Contains(fail.Err.Error(), "attachment limit") {
				t.Fatal("missing limit error")
			}
		})
	}
	limit.Store(0)
	for _, bad := range []string{"RIFF0000WAVE", "ID3\x04\x00\x00\x00\x00\x04\x00", "\x00\x00\x00\xffftypisom0000", "\xff\xfb\x90\x64"} {
		if err := os.WriteFile(file, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if res := tool.Run(ctx, args); res.Err == nil || res.ModelOutput != nil {
			t.Fatalf("accepted corrupt media: %+v", res)
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if tool.Run(cancelled, args).Err == nil {
		t.Error("ignored cancellation")
	}
}
