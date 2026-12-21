package tool

import (
	"context"
	"encoding/json"

	"github.com/afterlune/lune/core/internal/model"
)

// Tool is an executable function tool exposed through the Responses API.
type Tool interface {
	Definition() model.FunctionTool
	Run(context.Context, json.RawMessage) Result
}
