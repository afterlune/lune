package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"strings"

	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func (t ReadFileTool) readMedia(ctx context.Context, reader *bufio.Reader, path string, size int64, mime string, args readFileArgs) Result {
	kind, format, _ := strings.Cut(mime, "/")
	switch mime {
	case "audio/mpeg":
		format = "mp3"
	case "video/quicktime":
		format = "mov"
	}
	fail := func(reason string) Result {
		return Result{Err: fmt.Errorf("%s (%d bytes): %s; use command to inspect, convert or extract a smaller sample if available", mime, size, reason)}
	}
	if args.StartLine != nil || args.Limit != nil {
		return fail("start_line and limit apply only to text files")
	}
	media := model.MediaFromContext(ctx)
	switch kind {
	case "image":
		if !media.Images {
			return fail("the current model is not configured for image input")
		}
	case "audio":
		if !media.Audio {
			return fail("the current model is not configured for audio input")
		}
		if !media.AcceptsAudio(format) {
			return fail("the current protocol requires MP3 or WAV")
		}
	case "video":
		if !media.Video {
			return fail("the current model is not configured for video input")
		}
	}
	var maximum int64
	if t.mediaMaxBytes != nil {
		maximum = t.mediaMaxBytes.Load()
	}
	if maximum <= 0 {
		maximum = 10 << 20
	}
	if size > maximum {
		return fail(fmt.Sprintf("exceeds the configured %d byte attachment limit", maximum))
	}
	data, err := io.ReadAll(io.LimitReader(reader, size))
	if err != nil {
		return Result{Err: fmt.Errorf("read media %q: %w", path, err)}
	}
	if err := ctx.Err(); err != nil {
		return Result{Err: fmt.Errorf("read_file stopped: %w", err)}
	}
	if _, err := reader.Peek(1); err != io.EOF || int64(len(data)) != size {
		return fail("file changed during read")
	}
	if !validMediaContainer(mime, data) {
		return fail("invalid or truncated media container")
	}
	encoded := base64.StdEncoding.EncodeToString(data)
	var part model.ContentPart
	switch kind {
	case "image":
		part = model.InputImage{ImageURL: "data:" + mime + ";base64," + encoded, Detail: "auto"}
	case "audio":
		part = model.InputAudio{Format: format, Data: encoded}
	case "video":
		part = model.InputVideo{Format: format, Data: encoded}
	}
	message := fmt.Sprintf("Loaded %s %s (%d bytes) from %s.", format, kind, len(data), path)
	output := model.NewToolOutputParts(model.InputText{Text: message}, part)
	return Result{Output: message, Details: &publictool.ExecutionDetails{Output: message}, ModelOutput: &output}
}

func mediaMIME(data []byte) string {
	switch {
	case len(data) >= 8 && string(data[:8]) == "\x89PNG\r\n\x1a\n":
		return "image/png"
	case len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff:
		return "image/jpeg"
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return "image/webp"
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WAVE":
		return "audio/wav"
	case len(data) >= 12 && string(data[:4]) == "FORM" && string(data[8:12]) == "AIFF":
		return "audio/aiff"
	case len(data) >= 42 && string(data[:4]) == "fLaC" && data[4]&0x7f == 0 && string(data[5:8]) == "\x00\x00\x22":
		return "audio/flac"
	case len(data) >= 35 && string(data[:4]) == "OggS" && data[4] == 0:
		start := 27 + int(data[26])
		if start < len(data) && (bytes.HasPrefix(data[start:], []byte("OpusHead")) || bytes.HasPrefix(data[start:], []byte("\x01vorbis"))) {
			return "audio/ogg"
		}
	case len(data) >= 7 && data[0] == 0xff && data[1]&0xf6 == 0xf0 && data[2]&0x3c != 0x3c:
		return "audio/aac"
	case len(data) >= 4 && data[0] == 0xff && data[1]&0xe6 == 0xe2 && data[1]&0x18 != 8 && data[2]&0xf0 != 0xf0 && data[2]&12 != 12:
		return "audio/mpeg"
	case len(data) >= 16 && string(data[4:8]) == "ftyp" && binary.BigEndian.Uint32(data) >= 16:
		switch string(data[8:12]) {
		case "qt  ":
			return "video/quicktime"
		case "isom", "iso2", "iso4", "iso5", "iso6", "mp41", "mp42", "avc1", "M4V ", "dash":
			return "video/mp4"
		}
	case len(data) >= 12 && string(data[:4]) == "\x1a\x45\xdf\xa3" && bytes.Contains(data, []byte("\x42\x82\x84webm")):
		return "video/webm"
	}
	return ""
}

// ID3v2 stores the metadata length as four synchsafe bytes. Both MP3 and
// raw AAC may carry this tag, so inspect the frame that follows it.
func taggedAudioMIME(r io.ReaderAt, header []byte) string {
	if len(header) < 10 || header[3] < 2 || header[3] > 4 {
		return ""
	}
	var offset int64
	for _, b := range header[6:10] {
		if b >= 128 {
			return ""
		}
		offset = offset<<7 | int64(b)
	}
	offset += 10
	if header[3] == 4 && header[5]&0x10 != 0 {
		offset += 10
	}
	var frame [7]byte
	if _, err := r.ReadAt(frame[:], offset); err != nil {
		return ""
	}
	switch mime := mediaMIME(frame[:]); mime {
	case "audio/mpeg", "audio/aac":
		return mime
	}
	return ""
}

// Check structural bounds, not codec validity. Decoding belongs to the model.
func validMediaContainer(mime string, data []byte) bool {
	switch mime {
	case "audio/wav":
		return len(data) >= 44 && uint64(binary.LittleEndian.Uint32(data[4:8]))+8 <= uint64(len(data)) && bytes.Contains(data, []byte("fmt ")) && bytes.Contains(data, []byte("data"))
	case "audio/aiff":
		return len(data) >= 54 && uint64(binary.BigEndian.Uint32(data[4:8]))+8 <= uint64(len(data)) && bytes.Contains(data, []byte("COMM")) && bytes.Contains(data, []byte("SSND"))
	case "video/mp4", "video/quicktime":
		return uint64(binary.BigEndian.Uint32(data)) <= uint64(len(data)) && bytes.Contains(data, []byte("moov")) && bytes.Contains(data, []byte("mdat"))
	case "video/webm":
		return bytes.Contains(data, []byte("\x18\x53\x80\x67"))
	case "audio/flac":
		return len(data) > 42
	case "audio/mpeg", "audio/aac":
		return len(data) > 7
	}
	return true
}
