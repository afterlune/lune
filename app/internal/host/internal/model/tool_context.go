package model

import (
	"context"

	publicmodel "github.com/afterlune/lune/app/internal/host/model"
)

// WithInputAudioSupport marks tool execution with the active model profile's
// audio capability. Tools use this to preserve audio only for capable models.
func WithInputAudioSupport(ctx context.Context, supported bool) context.Context {
	return publicmodel.WithInputAudioSupport(ctx, supported)
}

func InputAudioSupported(ctx context.Context) bool {
	return publicmodel.InputAudioSupported(ctx)
}

func WithInputImageSupport(ctx context.Context, supported bool) context.Context {
	return publicmodel.WithInputImageSupport(ctx, supported)
}
