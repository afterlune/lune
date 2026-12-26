// Package embedded binds application tools to portable Lune sessions.
package embedded

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"github.com/afterlune/lune"
	registry "github.com/afterlune/lune/app/internal/host/internal/tool"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/permissions"
	"github.com/afterlune/lune/app/internal/host/tool"
)

// Bind routes portable calls through the same authorization and output
// handling as the application. Interactive requests fail closed.
func Bind(registrations []tool.Registration, policy tool.PermissionPolicy, media model.MediaSupport) ([]lune.Tool, error) {
	regs, err := registry.HostToolRegistrations(registrations)
	if err != nil {
		return nil, err
	}
	r, err := registry.NewRegistry(regs...)
	if err != nil {
		return nil, err
	}
	r.SetPermissionPolicy(policy)
	var defaults []lune.Tool
	for _, reg := range registrations {
		d := reg.Tool.Definition()
		def := lune.Definition{Name: d.Name, Description: d.Description, Schema: string(d.Parameters), Parallel: reg.Metadata.ReadOnly}
		switch reg.Metadata.PermissionClass {
		case tool.PermissionWorkspaceRead:
			def.Access = lune.Read
		case tool.PermissionWorkspaceWrite:
			def.Access = lune.Write
		case tool.PermissionNetwork:
			def.Access = lune.Network
		case tool.PermissionCommand:
			def.Access = lune.ExternalWrite
		default:
			return nil, fmt.Errorf("unsupported tool access for %s", d.Name)
		}
		defaults = append(defaults, lune.Tool{Definition: def, Run: func(ctx context.Context, input string) (lune.Content, error) {
			call := lune.Invocation(ctx)
			mode := tool.PermissionModeFromContext(ctx)
			if call.ID == "" || call.Name != def.Name || call.Input != input {
				return nil, errors.New("missing or mismatched tool invocation")
			}
			if _, ok := (permissions.Default{}).Resolve(mode); !ok {
				return nil, errors.New("unsupported tool permission mode")
			}
			ctx = tool.WithNoInteractiveDecisions(ctx, true)
			ctx = model.WithMediaSupport(ctx, media)

			output, err := r.ExecuteCallRecoverable(ctx, model.OutputFunctionCall{CallID: call.ID, Name: call.Name, Arguments: input})
			var blocked *tool.ExecutionBlockerError
			if errors.As(err, &blocked) {
				return nil, lune.ErrPermissionDenied
			}
			if err != nil {
				return nil, err
			}
			lune.SetPrivateReceipt(ctx, output.Private)
			return content(output.Output)
		}})
	}
	return defaults, nil
}

func content(out model.ToolOutput) (lune.Content, error) {
	if out.Text != nil {
		return lune.TextContent(*out.Text), nil
	}
	var parts lune.Content
	for _, part := range out.Parts {
		var mime, data string
		switch p := part.(type) {
		case model.InputText:
			parts = append(parts, lune.Text(p.Text))
			continue
		case model.InputImage:
			url, ok := strings.CutPrefix(p.ImageURL, "data:")
			var encoded bool
			mime, data, encoded = strings.Cut(url, ";base64,")
			if !ok || !encoded || !strings.HasPrefix(mime, "image/") {
				return nil, lune.ErrUnsupportedMedia
			}
		case model.InputAudio:
			mime, data = model.AudioMIME(p.Format), p.Data
		case model.InputVideo:
			mime, data = model.VideoMIME(p.Format), p.Data
		default:
			return nil, lune.ErrUnsupportedMedia
		}
		if mime == "" {
			return nil, lune.ErrUnsupportedMedia
		}
		raw, err := base64.StdEncoding.DecodeString(data)
		if err != nil {
			return nil, err
		}
		parts = append(parts, lune.Binary(mime, raw))
	}
	return parts, nil
}
