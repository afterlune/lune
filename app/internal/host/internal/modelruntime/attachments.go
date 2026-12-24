package modelruntime

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/afterlune/lune/app/internal/host/model"
)

// AttachmentLimits configures accepted input attachment limits.
type AttachmentLimits struct {
	MaxFiles      int
	MaxFileBytes  int64
	MaxTotalBytes int64
	// Explicit indicates if limits were explicitly configured, requiring rejection of unverified remote URLs.
	Explicit bool
}

// ValidateInputAttachments applies one count and decoded-byte budget to mixed media.
func ValidateInputAttachments(input *model.ResponseInput, limits AttachmentLimits) error {
	if input == nil {
		return nil
	}
	if limits.MaxFiles <= 0 {
		limits.MaxFiles = 5
	}
	if limits.MaxFileBytes <= 0 {
		limits.MaxFileBytes = 10 << 20
	}
	if limits.MaxTotalBytes <= 0 {
		limits.MaxTotalBytes = 20 << 20
	}
	count := 0
	var total int64
	for _, item := range input.Items {
		switch item.(type) {
		case model.ProviderContext, *model.ProviderContext:
			return errors.New("task input cannot contain provider continuation state")
		}
		for _, part := range inputParts(item) {
			var size int64
			var err error
			limit := min(limits.MaxFileBytes, limits.MaxTotalBytes-total)
			switch p := part.(type) {
			case model.InputImage:
				switch {
				case p.ImageURL != "" && p.FileID != "":
					return fmt.Errorf("attachment %d must use either image_url or file_id, not both", count+1)
				case p.ImageURL == "" && p.FileID == "":
					return fmt.Errorf("attachment %d has no image_url or file_id", count+1)
				case HasFoldedPrefix(p.ImageURL, "data:"):
					size, err = DataURLImageSize(p.ImageURL, limit, true)
				case limits.Explicit:
					return fmt.Errorf("attachment %d uses a remote URL or file_id whose size cannot be verified; supply a data:image/...;base64 payload or remove the byte limit", count+1)
				}
			case model.InputAudio:
				size, err = mediaSize(p.Data, limit)
			case model.InputVideo:
				size, err = mediaSize(p.Data, limit)
			default:
				continue
			}
			count++
			if count > limits.MaxFiles {
				return fmt.Errorf("attachments.maxFiles allows %d files", limits.MaxFiles)
			}
			if err != nil {
				return fmt.Errorf("attachment %d: %w", count, err)
			}
			if size > limits.MaxFileBytes {
				return fmt.Errorf("attachment %d exceeds attachments.maxFileBytes (%d bytes allowed)", count, limits.MaxFileBytes)
			}
			if size > limits.MaxTotalBytes-total {
				return fmt.Errorf("attachments exceed attachments.maxTotalBytes (%d bytes allowed)", limits.MaxTotalBytes)
			}
			total += size
		}
	}
	return nil
}

func mediaSize(data string, limit int64) (int64, error) {
	if data == "" {
		return 0, errors.New("empty media data")
	}
	reader := base64.NewDecoder(base64.StdEncoding.Strict(), strings.NewReader(data))
	size, err := io.Copy(io.Discard, io.LimitReader(reader, min(limit, int64(len(data)))+1))
	if err != nil || size == 0 {
		return 0, errors.New("invalid base64 media data")
	}
	return size, nil
}

func inputParts(item model.InputItem) []model.ContentPart {
	switch v := item.(type) {
	case model.InputMessage:
		return v.Content.Parts
	case model.InputFunctionCallOutput:
		return v.Output.Parts
	case model.InputCustomToolCallOutput:
		return v.Output.Parts
	case *model.InputMessage:
		if v != nil {
			return v.Content.Parts
		}
	case *model.InputFunctionCallOutput:
		if v != nil {
			return v.Output.Parts
		}
	case *model.InputCustomToolCallOutput:
		if v != nil {
			return v.Output.Parts
		}
	}
	return nil
}

// TaskInputImages extracts all image parts from input messages and tool results.
func TaskInputImages(input *model.ResponseInput) []model.InputImage {
	if input == nil {
		return nil
	}
	var images []model.InputImage
	for _, item := range input.Items {
		for _, part := range inputParts(item) {
			if image, ok := part.(model.InputImage); ok {
				images = append(images, image)
			}
		}
	}
	return images
}

// DataURLImageSize parses a base64 data URL and computes its byte size with optional limit.
func DataURLImageSize(value string, byteLimit int64, hasByteLimit bool) (int64, error) {
	header, payload, ok := strings.Cut(value, ",")
	if !ok || !HasFoldedPrefix(header, "data:image/") || !HasFoldedSuffix(header, ";base64") {
		return 0, errors.New("image data must use a base64 data:image URL")
	}
	if payload == "" {
		return 0, errors.New("image data is empty")
	}
	var reader io.Reader = base64.NewDecoder(base64.StdEncoding.Strict(), &URLPercentReader{value: payload})
	const maxInt64 = int64(1<<63 - 1)
	if hasByteLimit && byteLimit < maxInt64 {
		reader = io.LimitReader(reader, byteLimit+1)
	}
	size, err := io.Copy(io.Discard, reader)
	if err != nil {
		return 0, fmt.Errorf("image data is not valid base64: %w", err)
	}
	return size, nil
}

// URLPercentReader unescapes percent-encoded sequences in data URLs during decoding.
type URLPercentReader struct {
	value  string
	offset int
}

func (r *URLPercentReader) Read(destination []byte) (int, error) {
	if len(destination) == 0 {
		return 0, nil
	}
	read := 0
	for read < len(destination) && r.offset < len(r.value) {
		value := r.value[r.offset]
		if value != '%' {
			destination[read] = value
			read++
			r.offset++
			continue
		}
		if r.offset+2 >= len(r.value) {
			return read, errors.New("incomplete percent escape")
		}
		high, highOK := hexValue(r.value[r.offset+1])
		low, lowOK := hexValue(r.value[r.offset+2])
		if !highOK || !lowOK {
			return read, errors.New("invalid percent escape")
		}
		destination[read] = high<<4 | low
		read++
		r.offset += 3
	}
	if read == 0 {
		return 0, io.EOF
	}
	return read, nil
}

func hexValue(value byte) (byte, bool) {
	switch {
	case value >= '0' && value <= '9':
		return value - '0', true
	case value >= 'a' && value <= 'f':
		return value - 'a' + 10, true
	case value >= 'A' && value <= 'F':
		return value - 'A' + 10, true
	default:
		return 0, false
	}
}

func HasFoldedPrefix(value, prefix string) bool {
	return len(value) >= len(prefix) && strings.EqualFold(value[:len(prefix)], prefix)
}

func HasFoldedSuffix(value, suffix string) bool {
	return len(value) >= len(suffix) && strings.EqualFold(value[len(value)-len(suffix):], suffix)
}
