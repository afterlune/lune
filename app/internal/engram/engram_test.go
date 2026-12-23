package engram

import (
	"errors"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/extensions/mcp"
)

type fakeMCPController struct {
	servers     []mcp.ServerStatus
	enabled     []string
	enableError error
}

func (f *fakeMCPController) MCPServers() []mcp.ServerStatus {
	return f.servers
}

func (f *fakeMCPController) EnableMCPServer(name string) error {
	f.enabled = append(f.enabled, name)
	return f.enableError
}

func TestInstructionsOnlyWhenConfigured(t *testing.T) {
	if got := Instructions(nil); got != "" {
		t.Fatalf("instructions without Engram config = %q, want empty", got)
	}
	got := Instructions(map[string]mcp.ServerConfig{ServerName: {}})
	for _, required := range []string{"durable project memory", "mem_context", "mem_search", "mem_save", "credentials", "Do not write memory in Plan mode"} {
		if !strings.Contains(got, required) {
			t.Errorf("memory instructions missing %q", required)
		}
	}
	if strings.Contains(strings.ToLower(got), "lune") {
		t.Fatal("memory protocol includes product identity")
	}
}

func TestEnsureEnabled(t *testing.T) {
	configured := map[string]mcp.ServerConfig{ServerName: {}}
	otherServer := map[string]mcp.ServerConfig{"search": {}}

	t.Run("does not enable when Engram is absent", func(t *testing.T) {
		client := &fakeMCPController{}
		if err := EnsureEnabled(client, otherServer); err != nil {
			t.Fatalf("EnsureEnabled() error = %v", err)
		}
		if len(client.enabled) != 0 {
			t.Fatalf("enabled servers = %v, want none", client.enabled)
		}
	})

	t.Run("enables configured Engram", func(t *testing.T) {
		client := &fakeMCPController{}
		if err := EnsureEnabled(client, configured); err != nil {
			t.Fatalf("EnsureEnabled() error = %v", err)
		}
		if len(client.enabled) != 1 || client.enabled[0] != ServerName {
			t.Fatalf("enabled servers = %v, want [%q]", client.enabled, ServerName)
		}
	})

	t.Run("does not reconnect a restored connection", func(t *testing.T) {
		client := &fakeMCPController{servers: []mcp.ServerStatus{{Name: ServerName, Enabled: true, Connected: true}}}
		if err := EnsureEnabled(client, configured); err != nil {
			t.Fatalf("EnsureEnabled() error = %v", err)
		}
		if len(client.enabled) != 0 {
			t.Fatalf("enabled servers = %v, want no reconnect", client.enabled)
		}
	})

	t.Run("retries a restored disconnected server", func(t *testing.T) {
		client := &fakeMCPController{servers: []mcp.ServerStatus{{Name: ServerName, Enabled: true}}}
		if err := EnsureEnabled(client, configured); err != nil {
			t.Fatalf("EnsureEnabled() error = %v", err)
		}
		if len(client.enabled) != 1 || client.enabled[0] != ServerName {
			t.Fatalf("enabled servers = %v, want [%q]", client.enabled, ServerName)
		}
	})

	t.Run("returns connection failure", func(t *testing.T) {
		wantErr := errors.New("connection failed")
		client := &fakeMCPController{enableError: wantErr}
		if err := EnsureEnabled(client, configured); !errors.Is(err, wantErr) {
			t.Fatalf("EnsureEnabled() error = %v, want %v", err, wantErr)
		}
	})
}

func TestStatusMessage(t *testing.T) {
	tests := []struct {
		name    string
		servers []mcp.ServerStatus
		want    string
	}{
		{name: "missing", want: "automatic memory is off"},
		{name: "connected", servers: []mcp.ServerStatus{{Name: ServerName, Enabled: true, Connected: true}}, want: "Routine exchanges are not saved"},
		{name: "disconnected", servers: []mcp.ServerStatus{{Name: ServerName, Enabled: true, LastError: "not found"}}, want: "check `/mcp list`"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := StatusMessage(test.servers)
			if !strings.Contains(got, test.want) {
				t.Fatalf("StatusMessage() = %q, want substring %q", got, test.want)
			}
			if !strings.Contains(got, "extensions.mcp.engram") || strings.Contains(got, "mcpServers.engram") {
				t.Fatalf("StatusMessage() = %q, want extensions.mcp.engram path", got)
			}
		})
	}
}
