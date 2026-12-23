package model

import (
	"context"

	publicmodel "github.com/afterlune/lune/app/internal/host/model"
)

type MediaSupport = publicmodel.MediaSupport

func WithMediaSupport(ctx context.Context, s MediaSupport) context.Context {
	return publicmodel.WithMediaSupport(ctx, s)
}
