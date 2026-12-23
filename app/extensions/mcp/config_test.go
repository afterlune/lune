package mcp

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestDecodeServersAndOverridePolicy(t *testing.T) {
	policy := &OverridePolicy{
		AllowedTargets: map[string]Transport{
			"web_search":     "",
			"read_file":      TransportStdio,
			"command":        TransportStdio,
			"command_status": TransportStdio,
			"command_stop":   TransportStdio,
		},
		AtomicGroups: [][]string{{"command", "command_status", "command_stop"}},
	}

	raw := json.RawMessage(`{
		"local-files":{"transport":"stdio","command":"mcp-files","args":["--root","./data"],"env":{"MCP_TOKEN":"${MCP_TOKEN}"},"inheritEnv":["PATH"],"toolOverrides":{"web_search":"search"}},
		"remote-docs":{"transport":"streamable-http","url":"https://mcp.example.test/v1/mcp?region=west","clientMetadataURL":"https://client.example.test/oauth/lune.json"}
	}`)
	servers, err := DecodeServers(raw, policy)
	if err != nil {
		t.Fatalf("DecodeServers: %v", err)
	}
	if servers["local-files"].Env["MCP_TOKEN"] != "${MCP_TOKEN}" {
		t.Fatalf("env was modified: %#v", servers["local-files"].Env)
	}
	cloned := CloneServers(servers)
	cloned["local-files"].InheritEnv[0] = "CHANGED"
	cloned["local-files"].ToolOverrides["web_search"] = "changed"
	if servers["local-files"].InheritEnv[0] != "PATH" || servers["local-files"].ToolOverrides["web_search"] != "search" {
		t.Fatal("CloneServers shared nested slices or maps")
	}

	// Unknown fields rejected.
	if _, err := DecodeServers(json.RawMessage(`{"s":{"transport":"stdio","command":"x","extra":1}}`), policy); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("expected unknown field error, got %v", err)
	}

	// Without policy, ValidateServers permits arbitrary override target names.
	if err := ValidateServers(map[string]ServerConfig{
		"custom": {Transport: TransportStdio, Command: "c", ToolOverrides: map[string]string{"my_tool": "remote_tool"}},
	}); err != nil {
		t.Fatalf("ValidateServers rejected custom override without policy: %v", err)
	}

	invalid := []struct {
		name    string
		servers map[string]ServerConfig
		want    string
	}{
		{"unsupported target", map[string]ServerConfig{"s": {Transport: TransportStdio, Command: "c", ToolOverrides: map[string]string{"unknown": "r"}}}, "unsupported"},
		{"transport mismatch", map[string]ServerConfig{"s": {Transport: TransportStreamableHTTP, URL: "https://e.test", ToolOverrides: map[string]string{"read_file": "r"}}}, "requires stdio"},
		{"incomplete atomic group", map[string]ServerConfig{"s": {Transport: TransportStdio, Command: "c", ToolOverrides: map[string]string{"command": "start"}}}, "together"},
		{"duplicate owner", map[string]ServerConfig{
			"a": {Transport: TransportStdio, Command: "a", ToolOverrides: map[string]string{"web_search": "s1"}},
			"b": {Transport: TransportStdio, Command: "b", ToolOverrides: map[string]string{"web_search": "s2"}},
		}, "both override"},
		{"duplicate remote name", map[string]ServerConfig{"s": {Transport: TransportStdio, Command: "c", ToolOverrides: map[string]string{"web_search": "x", "read_file": "x"}}}, "multiple built-in tools"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateServersWithPolicy(tc.servers, policy); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ValidateServersWithPolicy err = %v, want %q", err, tc.want)
			}
		})
	}
}
