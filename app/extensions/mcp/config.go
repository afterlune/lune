package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/url"
	"slices"
	"sort"
	"strings"
)

// ConfigKey identifies the MCP extension configuration section in ProjectConfig.Extensions.
const ConfigKey = "mcp"

// Transport identifies an MCP server's configured transport.
type Transport string

const (
	TransportStdio          Transport = "stdio"
	TransportStreamableHTTP Transport = "streamable-http"
)

// ServerConfig describes a server endpoint. Env values are literal strings;
// no environment-variable expansion is performed.
type ServerConfig struct {
	Transport         Transport         `json:"transport"`
	Command           string            `json:"command,omitempty"`
	Args              []string          `json:"args,omitempty"`
	Env               map[string]string `json:"env,omitempty"`
	InheritEnv        []string          `json:"inheritEnv,omitempty"`
	URL               string            `json:"url,omitempty"`
	ClientMetadataURL string            `json:"clientMetadataURL,omitempty"`
	ToolOverrides     map[string]string `json:"toolOverrides,omitempty"`
}

// OverridePolicy defines which tool names an MCP server may override in a host
// composition, optional transport requirements per target, and groups of tools
// that must be overridden together by the same server.
type OverridePolicy struct {
	AllowedTargets map[string]Transport
	AtomicGroups   [][]string
}

// MemoryConfig controls workspace memory integration via the default engram MCP
// server. Memory is enabled by default; set Disabled to exclude it.
type MemoryConfig struct {
	Disabled bool
}

// ResolveServers removes the default engram MCP server when memory is disabled.
func ResolveServers(servers map[string]ServerConfig, memoryDisabled bool) map[string]ServerConfig {
	if !memoryDisabled || len(servers) == 0 {
		return servers
	}
	if _, exists := servers["engram"]; !exists {
		return servers
	}
	cloned := make(map[string]ServerConfig, len(servers)-1)
	for name, server := range servers {
		if name != "engram" {
			cloned[name] = server
		}
	}
	return cloned
}

// CloneServers returns a deep copy of an MCP server configuration map.
func CloneServers(servers map[string]ServerConfig) map[string]ServerConfig {
	if len(servers) == 0 {
		return nil
	}
	cloned := make(map[string]ServerConfig, len(servers))
	for name, server := range servers {
		server.Args = slices.Clone(server.Args)
		server.InheritEnv = slices.Clone(server.InheritEnv)
		server.Env = maps.Clone(server.Env)
		server.ToolOverrides = maps.Clone(server.ToolOverrides)
		cloned[name] = server
	}
	return cloned
}

// DecodeServers strictly decodes and validates the MCP extension JSON section.
func DecodeServers(raw json.RawMessage, policy *OverridePolicy) (map[string]ServerConfig, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	var servers map[string]ServerConfig
	if err := decoder.Decode(&servers); err != nil {
		return nil, fmt.Errorf("decode mcp config: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, fmt.Errorf("decode mcp config: expected one JSON object")
	}
	if err := ValidateServersWithPolicy(servers, policy); err != nil {
		return nil, err
	}
	return servers, nil
}

// EncodeServers serializes MCP server definitions for ProjectConfig.Extensions.
func EncodeServers(servers map[string]ServerConfig) (json.RawMessage, error) {
	if len(servers) == 0 {
		return nil, nil
	}
	data, err := json.Marshal(servers)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(data), nil
}

// ValidateServers validates MCP server definitions without host-specific tool
// override allowlists. Hosts with built-in tool override contracts should use
// ValidateServersWithPolicy.
func ValidateServers(servers map[string]ServerConfig) error {
	return ValidateServersWithPolicy(servers, nil)
}

// ValidateServersWithPolicy validates MCP server definitions and, when policy is
// non-nil, enforces allowed override targets, transport requirements, and atomic
// override groups owned by the composing host/preset.
func ValidateServersWithPolicy(servers map[string]ServerConfig, policy *OverridePolicy) error {
	names := make([]string, 0, len(servers))
	for name := range servers {
		names = append(names, name)
	}
	sort.Strings(names)
	overrideOwners := make(map[string]string)

	for _, name := range names {
		server := servers[name]
		if strings.TrimSpace(name) == "" || strings.TrimSpace(name) != name {
			return fmt.Errorf("extensions.mcp keys must be non-empty and unpadded")
		}
		switch server.Transport {
		case TransportStdio:
			if strings.TrimSpace(server.Command) == "" {
				return fmt.Errorf("extensions.mcp[%q] requires a non-empty command for stdio transport", name)
			}
			if strings.TrimSpace(server.Command) != server.Command {
				return fmt.Errorf("extensions.mcp[%q].command must not contain surrounding whitespace", name)
			}
			if strings.ContainsRune(server.Command, '\x00') {
				return fmt.Errorf("extensions.mcp[%q].command must not contain NUL", name)
			}
			if server.URL != "" {
				return fmt.Errorf("extensions.mcp[%q].url is only valid for streamable-http transport", name)
			}
			if server.ClientMetadataURL != "" {
				return fmt.Errorf("extensions.mcp[%q].clientMetadataURL is only valid for streamable-http transport", name)
			}
			for index, argument := range server.Args {
				if strings.ContainsRune(argument, '\x00') {
					return fmt.Errorf("extensions.mcp[%q].args[%d] must not contain NUL", name, index)
				}
			}
			if err := validateServerEnv(name, server.Env); err != nil {
				return err
			}
			if err := validateServerInheritedEnv(name, server.InheritEnv); err != nil {
				return err
			}
		case TransportStreamableHTTP:
			if server.Command != "" || server.Args != nil || server.Env != nil || server.InheritEnv != nil {
				return fmt.Errorf("extensions.mcp[%q] command, args, env, and inheritEnv are only valid for stdio transport", name)
			}
			if err := validateServerURL(server.URL); err != nil {
				return fmt.Errorf("extensions.mcp[%q].url: %w", name, err)
			}
			if server.ClientMetadataURL != "" {
				if err := validateClientMetadataURL(server.ClientMetadataURL); err != nil {
					return fmt.Errorf("extensions.mcp[%q].clientMetadataURL: %w", name, err)
				}
			}
		default:
			return fmt.Errorf("extensions.mcp[%q].transport must be %q or %q", name, TransportStdio, TransportStreamableHTTP)
		}
		targetNames := make([]string, 0, len(server.ToolOverrides))
		for targetName := range server.ToolOverrides {
			targetNames = append(targetNames, targetName)
		}
		sort.Strings(targetNames)
		remoteNames := make(map[string]bool, len(server.ToolOverrides))
		for _, targetName := range targetNames {
			remoteName := server.ToolOverrides[targetName]
			if strings.TrimSpace(targetName) == "" || strings.TrimSpace(targetName) != targetName {
				return fmt.Errorf("extensions.mcp[%q].toolOverrides keys must be non-empty and unpadded", name)
			}
			if policy != nil {
				requiredTransport, allowed := policy.AllowedTargets[targetName]
				if !allowed {
					return fmt.Errorf("extensions.mcp[%q].toolOverrides target %q is unsupported", name, targetName)
				}
				if requiredTransport != "" && server.Transport != requiredTransport {
					return fmt.Errorf("extensions.mcp[%q].toolOverrides[%q] requires %s", name, targetName, requiredTransport)
				}
			}
			if strings.TrimSpace(remoteName) == "" || strings.TrimSpace(remoteName) != remoteName {
				return fmt.Errorf("extensions.mcp[%q].toolOverrides[%q] must be a non-empty, unpadded MCP tool name", name, targetName)
			}
			if previous, exists := overrideOwners[targetName]; exists {
				return fmt.Errorf("extensions.mcp[%q] and extensions.mcp[%q] both override %q", previous, name, targetName)
			}
			if remoteNames[remoteName] {
				return fmt.Errorf("extensions.mcp[%q].toolOverrides maps multiple built-in tools to MCP tool %q", name, remoteName)
			}
			remoteNames[remoteName] = true
			overrideOwners[targetName] = name
		}
		if policy != nil {
			for _, group := range policy.AtomicGroups {
				matched := 0
				for _, targetName := range group {
					if _, ok := server.ToolOverrides[targetName]; ok {
						matched++
					}
				}
				if matched != 0 && matched != len(group) {
					return fmt.Errorf("extensions.mcp[%q].toolOverrides must map %s together", name, strings.Join(group, ", "))
				}
			}
		}
	}
	return nil
}

func validateServerInheritedEnv(name string, names []string) error {
	seen := make(map[string]string, len(names))
	for index, key := range names {
		if key == "" || strings.TrimSpace(key) != key || strings.ContainsAny(key, "=\x00") {
			return fmt.Errorf("extensions.mcp[%q].inheritEnv[%d] must be a non-empty, unpadded environment name without '=' or NUL", name, index)
		}
		folded := strings.ToLower(key)
		if previous, exists := seen[folded]; exists {
			return fmt.Errorf("extensions.mcp[%q].inheritEnv contains duplicate names %q and %q", name, previous, key)
		}
		seen[folded] = key
	}
	return nil
}

func validateClientMetadataURL(value string) error {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" || parsed.Path == "" || parsed.Path == "/" || parsed.RawQuery != "" || strings.TrimSpace(value) != value {
		return fmt.Errorf("must be an absolute HTTPS URL with a non-root path and no query, userinfo, or fragment")
	}
	return nil
}

func validateServerEnv(name string, env map[string]string) error {
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if key == "" || strings.ContainsAny(key, "=\x00") {
			return fmt.Errorf("extensions.mcp[%q].env keys must be non-empty and must not contain '=' or NUL", name)
		}
		if strings.ContainsRune(env[key], '\x00') {
			return fmt.Errorf("extensions.mcp[%q].env[%q] must not contain NUL", name, key)
		}
		for _, previous := range keys {
			if previous == key {
				break
			}
			if strings.EqualFold(previous, key) {
				return fmt.Errorf("extensions.mcp[%q].env keys must be unique regardless of case", name)
			}
		}
	}
	return nil
}

func validateServerURL(value string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("a URL is required for streamable-http transport")
	}
	if strings.TrimSpace(value) != value || strings.ContainsAny(value, " \t\r\n") {
		return fmt.Errorf("must be an absolute http or https URL without surrounding or embedded whitespace")
	}
	parsed, err := url.Parse(value)
	if err != nil || !parsed.IsAbs() || (!strings.EqualFold(parsed.Scheme, "http") && !strings.EqualFold(parsed.Scheme, "https")) || parsed.Host == "" {
		return fmt.Errorf("must be an absolute http or https URL with a host")
	}
	if parsed.User != nil {
		return fmt.Errorf("must not include userinfo")
	}
	if parsed.Fragment != "" || strings.Contains(value, "#") {
		return fmt.Errorf("must not include a fragment")
	}
	return nil
}
