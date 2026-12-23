package model

// ProtocolCapabilities describe the features a provider can enable in its profiles.
type ProtocolCapabilities struct {
	ServerCompaction bool
	InputAudio       bool
	InputVideo       bool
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
