package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/afterlune/lune/app/internal/host/ext"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

type publicToolAdapter struct {
	inner      publictool.Tool
	definition publicmodel.FunctionTool
}

func (t publicToolAdapter) Definition() publicmodel.FunctionTool { return t.definition }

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
		converted, err := modelruntime.ImportToolOutput(*result.ModelOutput)
		if err != nil {
			return Result{Err: fmt.Errorf("clone tool output: %w", err)}
		}
		out.ModelOutput = &converted
	}
	if len(result.TranscriptOnly) > 0 {
		cloned, err := modelruntime.ImportToolOutput(publicmodel.ToolOutput{Parts: result.TranscriptOnly})
		if err != nil {
			return Result{Err: fmt.Errorf("clone tool transcript: %w", err)}
		}
		out.TranscriptOnly = cloned.Parts
	}
	return out
}

func HostToolRegistrations(registrations []publictool.Registration) ([]ToolRegistration, error) {
	return hostToolRegistrations(registrations, false)
}

// HostOverrideToolRegistrations converts host tools for a replaceable group that
// may override built-in tools. The tool owner declares any atomic constraints.
func HostOverrideToolRegistrations(registrations []publictool.Registration) ([]ToolRegistration, error) {
	return hostToolRegistrations(registrations, true)
}

func hostToolRegistrations(registrations []publictool.Registration, override bool) ([]ToolRegistration, error) {
	converted := make([]ToolRegistration, 0, len(registrations))
	for _, registration := range registrations {
		if ext.IsNil(registration.Tool) {
			return nil, fmt.Errorf("%w: tool is nil", publictool.ErrInvalidTool)
		}
		definition := registration.Tool.Definition()
		if !registration.Metadata.Valid() {
			return nil, fmt.Errorf("%w: tool %q must declare a valid permission class", publictool.ErrInvalidTool, definition.Name)
		}
		if registration.Metadata.Category.Name == "" {
			return nil, fmt.Errorf("%w: tool %q must declare a category", publictool.ErrInvalidTool, definition.Name)
		}
		if definition.Name == "" || len(definition.Parameters) == 0 || !json.Valid(definition.Parameters) {
			return nil, fmt.Errorf("%w: tool definition must have a name and valid JSON parameters", publictool.ErrInvalidTool)
		}
		converted = append(converted, ToolRegistration{
			Tool: publicToolAdapter{inner: registration.Tool, definition: cloneFunctionTool(definition)},
			Metadata: modelruntime.ToolMetadata{
				Owner:    registration.Owner,
				Category: modelruntime.ToolCategory(registration.Metadata.Category), PermissionClass: modelruntime.ToolPermissionClass(registration.Metadata.PermissionClass),
				ReadOnly: registration.Metadata.ReadOnly, Delegates: registration.Metadata.Delegates, AlwaysVisible: registration.Metadata.AlwaysVisible,
				SuppressRepeatReadHint: registration.Metadata.SuppressRepeatReadHint,
				Timeout:                registration.Metadata.Timeout,
			},
			Aliases: slices.Clone(registration.Aliases), ReplaceSchema: override && registration.ReplaceSchema,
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

func publicMetadata(meta modelruntime.ToolMetadata) publictool.Metadata {
	return publictool.Metadata{
		Category:        publictool.Category(meta.Category),
		PermissionClass: publictool.PermissionClass(meta.PermissionClass),
		ReadOnly:        meta.ReadOnly, Delegates: meta.Delegates,
		AlwaysVisible:          meta.AlwaysVisible,
		SuppressRepeatReadHint: meta.SuppressRepeatReadHint,
		Timeout:                meta.Timeout,
	}
}
