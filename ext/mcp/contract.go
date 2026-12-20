// Package mcp connects host-configured MCP servers to a Lune Core runtime via
// extension slots, tool groups, and extension events.
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/afterlune/lune/core/ext"
	"github.com/afterlune/lune/core/model"
	"github.com/afterlune/lune/core/tool"
)

// ExtensionName identifies the MCP extension in host events and diagnostics.
const ExtensionName = "lune.mcp"

// EventOverrideChanged is the extension event type emitted when the
// implementation serving a configured tool group changes.
const EventOverrideChanged = "override_changed"

// Limits caps binary payloads returned by MCP prompts, resources, and tools.
type Limits struct {
	MaxBinaryBlocks int
	MaxFileBytes    int64
	MaxTotalBytes   int64
}

// ServerStatus reports the runtime status of one configured MCP server.
type ServerStatus struct {
	Name                   string    `json:"name"`
	Transport              Transport `json:"transport"`
	Endpoint               string    `json:"endpoint,omitempty"`
	Command                string    `json:"command,omitempty"`
	Enabled                bool      `json:"enabled"`
	Connected              bool      `json:"connected"`
	ToolCount              int       `json:"toolCount"`
	LastError              string    `json:"lastError,omitempty"`
	OverrideImplementation string    `json:"overrideImplementation,omitempty"`
	Retrying               bool      `json:"retrying,omitempty"`
}

// OverrideChange reports which implementation serves a configured tool group.
type OverrideChange struct {
	Server         string   `json:"server"`
	Tools          []string `json:"tools"`
	Implementation string   `json:"implementation"`
	Reason         string   `json:"reason"`
}

// BrowserOpener controls how interactive authorization URLs are presented to the user.
type BrowserOpener interface {
	Open(ctx context.Context, target string) error
}

// CredentialStorage abstracts persistence for OAuth tokens and credentials.
type CredentialStorage interface {
	Get(service, account string) ([]byte, error)
	Set(service, account string, data []byte) error
	Delete(service, account string) error
}

// PromptArgument describes one argument accepted by an MCP prompt.
type PromptArgument struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Required    bool   `json:"required,omitempty"`
}

// Prompt is metadata for a prompt exposed by an MCP server.
type Prompt struct {
	Name        string           `json:"name"`
	Title       string           `json:"title,omitempty"`
	Description string           `json:"description,omitempty"`
	Arguments   []PromptArgument `json:"arguments,omitempty"`
}

// PromptResult contains the provider-neutral messages returned by a prompt.
type PromptResult struct {
	Description string               `json:"description,omitempty"`
	Input       *model.ResponseInput `json:"input,omitempty"`
}

// Resource is metadata for a readable MCP resource.
type Resource struct {
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	MIMEType    string `json:"mimeType,omitempty"`
	Size        int64  `json:"size,omitempty"`
}

// ResourceTemplate describes a URI pattern exposed by an MCP server.
type ResourceTemplate struct {
	URITemplate string `json:"uriTemplate"`
	Name        string `json:"name"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	MIMEType    string `json:"mimeType,omitempty"`
}

// ErrServerLifecycleChanged identifies a host MCP request canceled because
// its server was disabled, reconnected, or the Core was closed.
var ErrServerLifecycleChanged = errors.New("MCP server lifecycle changed")

// Extension wraps a Manager as an ext.Extension so Core closes it during shutdown
// and publishes override change events through ext.Host.
type Extension struct {
	manager *Manager
	host    ext.Host
}

// NewExtension wraps an existing Manager as a Core extension.
func NewExtension(manager *Manager) *Extension {
	return &Extension{manager: manager}
}

// SetManager binds a Manager created after Core construction so LIFO shutdown
// closes MCP before earlier-registered extensions such as storage.
func (e *Extension) SetManager(manager *Manager) {
	if e != nil {
		e.manager = manager
	}
}

func (e *Extension) Name() string { return ExtensionName }

func (e *Extension) Install(host ext.Host) error {
	e.host = host
	return nil
}

func (e *Extension) Close(ctx context.Context) error {
	if e == nil || e.manager == nil {
		return nil
	}
	return e.manager.Close(ctx)
}

func (e *Extension) EmitOverrideChange(change OverrideChange) {
	if e == nil || e.host == nil {
		return
	}
	payload, err := json.Marshal(change)
	if err != nil {
		return
	}
	_ = e.host.EmitExtensionEvent(context.Background(), "", ExtensionName, EventOverrideChanged, payload)
}

// DecodeOverrideChange decodes an MCP tool-override extension event payload.
func DecodeOverrideChange(extName, eventType string, payload json.RawMessage) (OverrideChange, bool) {
	if extName != ExtensionName || eventType != EventOverrideChanged || len(payload) == 0 {
		return OverrideChange{}, false
	}
	var change OverrideChange
	if err := json.Unmarshal(payload, &change); err != nil {
		return OverrideChange{}, false
	}
	return change, true
}

// Unused import guards for shared option contracts.
var _ = slog.Default
var _ = tool.Registration{}
