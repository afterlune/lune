// Package mcpapi contains the contracts used by the legacy MCP integration.
package mcpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	projectconfig "github.com/afterlune/lune/core/internal/config"
	"github.com/afterlune/lune/core/model"
	"github.com/afterlune/lune/core/tool"
)

type Limits struct {
	MaxBinaryBlocks int
	MaxFileBytes    int64
	MaxTotalBytes   int64
}

type ServerStatus struct {
	Name                   string
	Transport              projectconfig.MCPTransport
	Endpoint               string
	Command                string
	Enabled                bool
	Connected              bool
	ToolCount              int
	LastError              string
	OverrideImplementation string
	Retrying               bool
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

type PromptArgument struct {
	Name        string
	Description string
	Required    bool
}

type Prompt struct {
	Name        string
	Title       string
	Description string
	Arguments   []PromptArgument
}

type PromptResult struct {
	Description string
	Input       *model.ResponseInput
}

type Resource struct {
	URI         string
	Name        string
	Title       string
	Description string
	MIMEType    string
	Size        int64
}

type ResourceTemplate struct {
	URITemplate string
	Name        string
	Title       string
	Description string
	MIMEType    string
}

var ErrServerLifecycleChanged = errors.New("MCP server lifecycle changed")

type Manager interface {
	List() []ServerStatus
	Enable(string) error
	Disable(string) error
	Authorize(context.Context, string) error
	OpenElicitationURL(string, string) error
	RestoreEnabled() []error
	UpdateServers(map[string]projectconfig.MCPServerConfig, Limits) []error
	SetLimits(Limits)
	Close(context.Context) error
	ListPrompts(context.Context, string) ([]Prompt, error)
	GetPrompt(context.Context, string, string, map[string]string) (PromptResult, error)
	ListResources(context.Context, string) ([]Resource, error)
	ListResourceTemplates(context.Context, string) ([]ResourceTemplate, error)
	ReadResource(context.Context, string, string) (*model.ResponseInput, error)
}

type Options struct {
	Workspace            string
	StateDir             string
	RestoreEnabled       bool
	Logger               *slog.Logger
	Servers              map[string]projectconfig.MCPServerConfig
	Limits               Limits
	ReplaceToolOverrides func(string, string, []tool.Registration) error
	OnOverrideChange     func(OverrideChange)
	RequestInteraction   func(context.Context, string, string, json.RawMessage) (json.RawMessage, error)
	Browser              BrowserOpener
	Credentials          CredentialStorage
}

type Factory func(Options, func(string, []tool.Registration) error) (Manager, error)
