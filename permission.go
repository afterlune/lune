package lune

import "errors"

// ErrPermissionDenied is a definitive refusal from Config.Authorize or a
// tool's own authorization gate. A tool may return it only before dispatch.
// The model sees a bounded denial, never the authorizer's private error text.
var ErrPermissionDenied = errors.New("permission denied")

// Access declares the capability required by a tool. The host enforces it.
type Access uint8

const (
	Read Access = iota
	Write
	Network
	ExternalWrite
)
