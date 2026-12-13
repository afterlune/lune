// Package modeldefaults assembles the model adapters shipped with Core.
package modeldefaults

import (
	"fmt"
	"github.com/afterlune/lune/core/adapters/anthropic"
	"github.com/afterlune/lune/core/adapters/chatcompletions"
	"github.com/afterlune/lune/core/adapters/gemini"
	"github.com/afterlune/lune/core/adapters/responses"
	"github.com/afterlune/lune/core/model"
)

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
