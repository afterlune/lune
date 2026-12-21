package tool

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/afterlune/lune/core/internal/model"
	publicmodel "github.com/afterlune/lune/core/model"
	publictool "github.com/afterlune/lune/core/tool"
)

type publicToolAdapter struct {
	inner      publictool.Tool
	definition model.FunctionTool
}

func (t publicToolAdapter) Definition() model.FunctionTool { return t.definition }

func unwrapPublicTool(t Tool) any {
	if adapter, ok := t.(publicToolAdapter); ok {
		return adapter.inner
	}
	return t
}

func (t publicToolAdapter) ExecutionFingerprint() string {
	identified, ok := t.inner.(interface{ ExecutionFingerprint() string })
	if !ok {
		return ""
	}
	return identified.ExecutionFingerprint()
}

func (t publicToolAdapter) Available(ctx context.Context) bool {
	if avail, ok := t.inner.(interface{ Available(context.Context) bool }); ok {
		return avail.Available(ctx)
	}
	return true
}

func (t publicToolAdapter) Run(ctx context.Context, arguments json.RawMessage) Result {
	result := t.inner.Run(ctx, arguments)
	out := Result{Output: result.Output, Err: result.Err, Details: result.Details}
	if result.ModelOutput != nil {
		var converted model.ToolOutput
		if err := publicToolJSONRoundTrip(result.ModelOutput, &converted); err != nil {
			return Result{Err: fmt.Errorf("decode host tool output: %w", err)}
		}
		out.ModelOutput = &converted
	}
	if len(result.TranscriptOnly) > 0 {
		data, err := json.Marshal(publicmodel.NewToolOutputParts(result.TranscriptOnly...))
		if err != nil {
			return Result{Err: fmt.Errorf("encode host tool transcript output: %w", err)}
		}
		var converted model.ToolOutput
		if err := json.Unmarshal(data, &converted); err != nil {
			return Result{Err: fmt.Errorf("decode host tool transcript output: %w", err)}
		}
		out.TranscriptOnly = converted.Parts
	}
	return out
}

func publicToolJSONRoundTrip(source, destination any) error {
	data, err := json.Marshal(source)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, destination)
}

func HostToolRegistrations(registrations []publictool.Registration) ([]ToolRegistration, error) {
	return hostToolRegistrations(registrations, false, false)
}

// HostOverrideToolRegistrations converts host tools for runtime registration,
// allowing built-in tool overrides while enforcing that command, command_status,
// and command_stop are overridden together.
func HostOverrideToolRegistrations(registrations []publictool.Registration) ([]ToolRegistration, error) {
	commandOverrides := make(map[string]bool, 3)
	for _, registration := range registrations {
		if registration.Tool == nil {
			continue
		}
		name := registration.Tool.Definition().Name
		if name == "command" || name == "command_status" || name == "command_stop" {
			commandOverrides[name] = true
		}
	}
	if len(commandOverrides) != 0 && len(commandOverrides) != 3 {
		return nil, fmt.Errorf("%w: command, command_status, and command_stop must be overridden together", publictool.ErrInvalidTool)
	}
	return hostToolRegistrations(registrations, false, true)
}

func MCPToolRegistrations(registrations []publictool.Registration) ([]ToolRegistration, error) {
	return hostToolRegistrations(registrations, false, true)
}

// StartupToolRegistrations allows replacing the default command tool at startup.
func StartupToolRegistrations(registrations []publictool.Registration) ([]ToolRegistration, error) {
	return hostToolRegistrations(registrations, true, false)
}

func hostToolRegistrations(registrations []publictool.Registration, startup, mcpOverride bool) ([]ToolRegistration, error) {
	converted := make([]ToolRegistration, 0, len(registrations))
	for _, registration := range registrations {
		if registration.Tool == nil {
			return nil, fmt.Errorf("%w: tool is nil", publictool.ErrInvalidTool)
		}
		definition := registration.Tool.Definition()
		if !mcpOverride && !startup && (definition.Name == "command_status" || definition.Name == "command_stop" || definition.Name == "command") {
			return nil, fmt.Errorf("%w: tool name is reserved: %s", publictool.ErrInvalidTool, definition.Name)
		}
		if !registration.Metadata.Valid() {
			return nil, fmt.Errorf("%w: tool %q must declare a valid permission class", publictool.ErrInvalidTool, definition.Name)
		}
		if registration.Metadata.Category.Name == "" {
			return nil, fmt.Errorf("%w: tool %q must declare a category", publictool.ErrInvalidTool, definition.Name)
		}
		if definition.Name == "" || len(definition.Parameters) == 0 || !json.Valid(definition.Parameters) {
			return nil, fmt.Errorf("%w: tool definition must have a name and valid JSON parameters", publictool.ErrInvalidTool)
		}
		var category model.ToolCategory
		if err := publicToolJSONRoundTrip(registration.Metadata.Category, &category); err != nil {
			return nil, fmt.Errorf("convert category for host tool: %w", err)
		}
		converted = append(converted, ToolRegistration{
			Tool: publicToolAdapter{inner: registration.Tool, definition: cloneFunctionTool(definition)},
			Metadata: model.ToolMetadata{
				Category: category, PermissionClass: model.ToolPermissionClass(registration.Metadata.PermissionClass),
				ReadOnly: registration.Metadata.ReadOnly, AlwaysVisible: registration.Metadata.AlwaysVisible,
				Timeout: registration.Metadata.Timeout,
			},
		})
	}
	return converted, nil
}

type invocationIDContextKey struct{}

func withCallID(ctx context.Context, callID string) context.Context {
	return context.WithValue(ctx, invocationIDContextKey{}, callID)
}

func callIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	callID, _ := ctx.Value(invocationIDContextKey{}).(string)
	return callID
}

func publicMetadata(meta model.ToolMetadata) publictool.Metadata {
	return publictool.Metadata{
		Category: publictool.Category{
			Name:        meta.Category.Name,
			Description: meta.Category.Description,
		},
		PermissionClass: publictool.PermissionClass(meta.PermissionClass),
		ReadOnly:        meta.ReadOnly,
		AlwaysVisible:   meta.AlwaysVisible,
		Timeout:         meta.Timeout,
	}
}
