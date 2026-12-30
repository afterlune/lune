package model

// CompactionSupport describes independent operations, not wire formats.
// Explicit providers return a replacement window for the submitted input.
// InlineMinimum is the minimum supported threshold in tokens. Zero disables
// compaction during ordinary generation.
type CompactionSupport struct {
	Explicit      bool  `json:"explicit,omitempty"`
	InlineMinimum int64 `json:"inline_minimum,omitempty"`
}

// Supports checks a pinned task without upgrading it on provider reload.
func (s CompactionSupport) Supports(required CompactionSupport) bool {
	return (required.InlineMinimum == 0 || s.InlineMinimum > 0 && s.InlineMinimum <= required.InlineMinimum) && (!required.Explicit || s.Explicit)
}

func (s CompactionSupport) Available() bool { return s.Explicit || s.InlineMinimum > 0 }

// ProtocolCapabilities describe the features a provider can enable in its profiles.
type ProtocolCapabilities struct {
	Compaction CompactionSupport
	// Managed accounts may enable compaction without a user-configured endpoint.
	CompactionByDefault bool
	InputAudio          bool
	InputVideo          bool
	// ExtendedAudio allows FLAC, AAC, Ogg and AIFF in addition to MP3 and WAV.
	ExtendedAudio           bool
	RequiresMaxOutputTokens bool
	// CredentialScopedContext binds native conversation state to the credential
	// as well as the configured endpoint, provider and model.
	CredentialScopedContext bool
}

// ProtocolAdapter creates providers for a named wire protocol. Runtime copies
// the registrations at construction and reuses them during configuration reload.
type ProtocolAdapter struct {
	Protocol       string
	Capabilities   ProtocolCapabilities
	DefaultBaseURL string
	NewProvider    func(name string, config ProviderConfig) (Provider, error)
}

// ProtocolCapabilityProvider optionally describes a directly supplied Provider.
type ProtocolCapabilityProvider interface {
	ProtocolCapabilities() ProtocolCapabilities
}
