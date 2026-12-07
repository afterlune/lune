package main

import (
	"fmt"
	"io"
	"strings"
	"testing"
)

func TestValidateConfigBindsCommandProtocols(t *testing.T) {
	for _, tc := range []struct {
		name, provider, profileFields, wantError string
	}{
		{"responses", `{"protocol":"responses","baseURL":"http://127.0.0.1"}`, "", ""},
		{"anthropic", `{"protocol":"anthropic-messages","baseURL":"http://127.0.0.1"}`, `,"maxOutputTokens":256`, ""},
		{"gemini", `{"protocol":"gemini-native","apiKey":"fixture"}`, "", ""},
		{"unknown", `{"protocol":"unknown"}`, "", "requires a registered adapter"},
		{"anthropic without output limit", `{"protocol":"anthropic-messages","baseURL":"http://127.0.0.1"}`, "", "requires maxOutputTokens"},
		{"gemini without key", `{"protocol":"gemini-native"}`, "", "requires an API key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame := fmt.Sprintf(`{"models":{"providers":{"fixture":%s},"profiles":{"main":{"provider":"fixture","model":"fixture-model"%s}},"defaultProfile":"main"}}`+"\n", tc.provider, tc.profileFields)
			err := validateConfig(io.NopCloser(strings.NewReader(frame)))
			if tc.wantError == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("validateConfig error = %v, want %q", err, tc.wantError)
			}
		})
	}
}

func TestReadStartupConfigPreservesRuntimeFrames(t *testing.T) {
	const frame = `{"models":{"providers":{"fixture":{"protocol":"responses","baseURL":"http://127.0.0.1","apiKey":"fixture"}},"profiles":{"fixture":{"provider":"fixture","model":"fixture-model"}},"defaultProfile":"fixture"}}`
	const rpc = "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"runtime.hello\"}\n"
	cfg, input, err := readStartupConfig(io.NopCloser(strings.NewReader(frame + "\n" + rpc)))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Models.DefaultProfile != "fixture" {
		t.Fatalf("unexpected configuration: %s", cfg.Models.DefaultProfile)
	}
	rest, err := io.ReadAll(input)
	if err != nil || string(rest) != rpc {
		t.Fatalf("following frame = %q, error = %v", rest, err)
	}

	for _, bad := range []string{"null\n", "{}\n", frame, frame + "{}\n", strings.Repeat("x", maxStartupConfig) + "\n"} {
		if _, _, err := readStartupConfig(io.NopCloser(strings.NewReader(bad))); err == nil {
			t.Fatalf("accepted invalid startup configuration with %d bytes", len(bad))
		}
	}
}
