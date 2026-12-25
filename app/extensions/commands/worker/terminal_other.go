//go:build !linux || (!amd64 && !arm64)

package worker

import (
	"context"
	"errors"

	"github.com/afterlune/lune/app/internal/host/tool"
)

func (h Handle) terminal(context.Context, tool.CommandRequest, func(tool.TerminalScreen)) (tool.CommandResult, error) {
	return tool.CommandResult{}, errors.New("interactive terminal is unsupported on this platform")
}
