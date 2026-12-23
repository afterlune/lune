package lune

// Access declares the capability required by a tool. The host enforces it.
type Access uint8

const (
	Read Access = iota
	Write
	Network
	ExternalWrite
)
