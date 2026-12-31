package platform

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"

	"github.com/egoist/mygo/plugins/screencapture"
	"golang.org/x/image/draw"
)

func Screenshot(ctx context.Context, display int64) ([]byte, error) {
	img, err := screencapture.Capture(ctx, screencapture.DisplaySource(display), screencapture.Options{HideCursor: true})
	if err != nil {
		return nil, errors.New("screen capture unavailable or cancelled · check system permissions")
	}
	return encodeShot(img)
}

func encodeShot(img image.Image) ([]byte, error) {
	b := img.Bounds()
	if b.Empty() {
		return nil, errors.New("empty screenshot")
	}
	for _, size := range []int{2048, 1600, 1280, 960} {
		scaled := img
		if max(b.Dx(), b.Dy()) > size {
			scale := float64(size) / float64(max(b.Dx(), b.Dy()))
			dst := image.NewRGBA(image.Rect(0, 0, max(1, int(scale*float64(b.Dx()))), max(1, int(scale*float64(b.Dy())))))
			draw.ApproxBiLinear.Scale(dst, dst.Bounds(), img, b, draw.Src, nil)
			scaled = dst
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, scaled, &jpeg.Options{Quality: 85}); err != nil {
			return nil, err
		}
		if buf.Len() <= 2<<20 {
			return buf.Bytes(), nil
		}
	}
	return nil, errors.New("screenshot exceeds attachment limit")
}
