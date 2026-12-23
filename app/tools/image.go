package tools

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"strings"

	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func (t ReadFileTool) readImage(ctx context.Context, reader io.Reader, path string, size int64, mime string) Result {
	var maximum int64
	if t.imageMaxBytes != nil {
		maximum = t.imageMaxBytes.Load()
	}
	if maximum <= 0 {
		maximum = 10 << 20
	}
	if size > maximum {
		return Result{Err: fmt.Errorf("image exceeds the configured %d byte attachment limit", maximum)}
	}
	data, err := io.ReadAll(io.LimitReader(reader, maximum+1))
	if err != nil {
		return Result{Err: fmt.Errorf("read image %q: %w", path, err)}
	}
	if int64(len(data)) > maximum {
		return Result{Err: fmt.Errorf("image exceeds the configured %d byte attachment limit", maximum)}
	}
	if err := ctx.Err(); err != nil {
		return Result{Err: fmt.Errorf("read_file stopped: %w", err)}
	}
	dataURL := "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)
	message := fmt.Sprintf("Loaded %s image (%d bytes) from %s.", strings.TrimPrefix(mime, "image/"), len(data), path)
	return Result{
		Output:  message,
		Details: &publictool.ExecutionDetails{Output: message},
		ModelOutput: func() *model.ToolOutput {
			output := model.NewToolOutputParts(model.InputText{Text: message}, model.InputImage{ImageURL: dataURL, Detail: "auto"})
			return &output
		}(),
	}
}

func imageMIME(data []byte) string {
	switch {
	case len(data) >= 8 && string(data[:8]) == "\x89PNG\r\n\x1a\n":
		return "image/png"
	case len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff:
		return "image/jpeg"
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return "image/webp"
	default:
		return ""
	}
}
