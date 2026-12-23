//go:build !windows && !darwin && !(linux && (amd64 || arm64))

package sandbox

import (
	"context"
	"errors"
	"io"

	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func runPlatform(context.Context, publictool.CommandRequest, io.Writer) error {
	return errors.New("kernel command sandbox is supported only on Windows, Linux, and macOS")
}

func platformDiagnostics() DiagnosticsInfo {
	return DiagnosticsInfo{Backend: "unsupported"}
}

func runChild(publictool.CommandRequest, bool, bool) error {
	return errors.New("sandbox child mode is supported only on Linux")
}
