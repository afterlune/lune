// Package modeladapters assembles the built-in model protocol adapters.
package modeladapters

import (
	"fmt"

	"github.com/afterlune/lune/app/adapters/model/anthropic"
	"github.com/afterlune/lune/app/adapters/model/chatcompletions"
	"github.com/afterlune/lune/app/adapters/model/gemini"
	"github.com/afterlune/lune/app/adapters/model/responses"
	"github.com/afterlune/lune/app/internal/host/model"
)

// Adapters returns the default model protocol adapters.
func Adapters() []model.ProtocolAdapter {
	return []model.ProtocolAdapter{
		responses.Adapter(nil),
		chatcompletions.Adapter(nil),
		anthropic.Adapter(nil),
		gemini.Adapter(nil),
	}
}

// WithOverrides returns the default adapters with host adapters taking
// precedence by name. Duplicate host registrations are still an error.
func WithOverrides(overrides []model.ProtocolAdapter) ([]model.ProtocolAdapter, error) {
	seen := make(map[string]bool, len(overrides))
	for _, adapter := range overrides {
		if seen[adapter.Protocol] {
			return nil, fmt.Errorf("duplicate model protocol adapter %q", adapter.Protocol)
		}
		seen[adapter.Protocol] = true
	}
	result := append([]model.ProtocolAdapter(nil), overrides...)
	for _, adapter := range Adapters() {
		if !seen[adapter.Protocol] {
			result = append(result, adapter)
		}
	}
	return result, nil
}
