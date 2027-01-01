// Package runtimehost lets an application expose the Core Runtime Protocol through its own HTTP server.
package runtimehost

import (
	"errors"
	"strings"

	"github.com/afterlune/lune/app/extensions/rpc/rpcserver"
	lunecore "github.com/afterlune/lune/app/internal/host"
)

// Server handles authenticated Runtime Protocol WebSocket upgrades at /v1/runtime.
// The host supplies the listener, transport security, and any additional origin checks.
type Server = rpcserver.Server

type SessionPreferences = rpcserver.SessionPreferences

// Options configures the host boundary. When MaxPermissionMode is omitted,
// the Core's current mode becomes both the initial session mode and the host
// maximum for remote sessions.
type Options struct {
	Preferences       *SessionPreferences
	AllowedOrigins    []string
	MaxPermissionMode lunecore.PermissionMode
	MCP               rpcserver.MCPController
	Commands          rpcserver.CommandController
	AskUser           rpcserver.AskUserController
	Goals             rpcserver.GoalController
}

// New creates a host for a single Core. A bearer token is required for every connection.
func New(client *lunecore.Core, token string) (*Server, error) {
	return NewWithOptions(client, token, Options{})
}

// NewWithOptions creates a host for one Core with an optional permission cap.
func NewWithOptions(client *lunecore.Core, token string, options Options) (*Server, error) {
	if strings.TrimSpace(token) == "" {
		return nil, errors.New("runtime host requires an access token")
	}
	return newServer(client, token, options)
}

// NewEmbedded builds a process-local dispatcher. With no bearer token
// its HTTP handler rejects every request.
func NewEmbedded(client *lunecore.Core, opts Options) (*Server, error) {
	return newServer(client, "", opts)
}

func newServer(client *lunecore.Core, token string, options Options) (*Server, error) {
	if client == nil {
		return nil, errors.New("core is required")
	}
	maxMode := options.MaxPermissionMode
	if maxMode == "" {
		maxMode = client.PermissionMode()
	}
	return rpcserver.NewWithOptions(client, token, rpcserver.ServerOptions{
		Preferences: options.Preferences, AllowedOrigins: options.AllowedOrigins, MaxPermissionMode: maxMode, MCP: options.MCP, Commands: options.Commands, AskUser: options.AskUser, Goals: options.Goals,
	})
}
