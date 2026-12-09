package lune

import _ "embed"

//go:embed config.example.json
var exampleConfig string

// ExampleConfig returns the configuration template shipped in release archives.
func ExampleConfig() string {
	return exampleConfig
}
