package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"path/filepath"
	"reflect"
	"sort"
	"sync"
	"sync/atomic"

	projectconfig "github.com/afterlune/lune/core/internal/config"
	"github.com/afterlune/lune/core/internal/mcpapi"
	"github.com/afterlune/lune/core/internal/model"
	publictool "github.com/afterlune/lune/core/tool"
)

type Limits = mcpapi.Limits

type InteractionHandler func(context.Context, string, string, json.RawMessage) (json.RawMessage, error)

type Options struct {
	Workspace string
	StateDir  string
	// RestoreEnabled loads and persists enabled server state when true.
	RestoreEnabled         bool
	restoreEngramByDefault bool
	Logger                 *slog.Logger
	Servers                map[string]projectconfig.MCPServerConfig
	ReplaceTools           func(string, []publictool.Registration) error
	ReplaceToolOverrides   func(string, string, []publictool.Registration) error
	OnOverrideChange       func(mcpapi.OverrideChange)
	Limits                 Limits
	RequestInteraction     InteractionHandler
	Browser                BrowserOpener
	Credentials            CredentialStorage
}

type ServerStatus = mcpapi.ServerStatus

var nextManagerID atomic.Uint64

type Manager struct {
	id                     uint64
	mu                     sync.Mutex
	connectGate            chan struct{}
	generations            map[string]uint64
	connecting             map[string]context.CancelFunc
	logger                 *slog.Logger
	workspace              string
	stateFile              string
	restoreEnabled         bool
	restoreEngramByDefault bool
	servers                map[string]projectconfig.MCPServerConfig
	replaceTools           func(string, []publictool.Registration) error
	replaceToolOverrides   func(string, string, []publictool.Registration) error
	onOverrideChange       func(mcpapi.OverrideChange)
	retrying               map[string]context.CancelFunc
	background             sync.WaitGroup
	limits                 Limits
	interact               InteractionHandler
	browser                BrowserOpener
	credentials            CredentialStorage
	enabled                map[string]bool
	instances              map[string]*serverInstance
	errors                 map[string]string
	closed                 bool
	closeDone              chan struct{}
	closeErr               error
}

type serverInstance struct {
	retiring          bool // guarded by the manager mutex
	probing           bool // guarded by the manager mutex
	connecting        bool // guarded by the manager mutex
	refreshing        bool // guarded by the manager mutex
	refreshPending    bool // guarded by the manager mutex
	identity          string
	client            transport
	tools             []*remoteTool
	category          model.ToolCategory
	config            projectconfig.MCPServerConfig
	owner             *Manager
	nextHostOperation uint64
	hostOperations    map[uint64]context.CancelCauseFunc
	hostOperationsWG  sync.WaitGroup
	commandsMu        sync.Mutex
	commands          map[string]commandOwner
}

var ErrServerLifecycleChanged = mcpapi.ErrServerLifecycleChanged

type remoteTool struct {
	server     *serverInstance
	serverName string
	remoteName string
	definition model.FunctionTool
	readOnly   bool
	bindings   []headerBinding
}

func NewManager(options Options) (*Manager, error) {
	if options.ReplaceTools == nil {
		return nil, errors.New("MCP manager requires a tool registry")
	}
	if err := projectconfig.ValidateMCPServers(options.Servers); err != nil {
		return nil, err
	}
	for _, server := range options.Servers {
		if len(server.ToolOverrides) > 0 && options.ReplaceToolOverrides == nil {
			return nil, errors.New("MCP manager requires a built-in tool override registry")
		}
	}
	if options.Workspace == "" || options.StateDir == "" {
		return nil, errors.New("MCP manager requires workspace and state directory")
	}
	if options.Logger == nil {
		options.Logger = slog.Default()
	}
	options.Limits = normalizeLimits(options.Limits)
	browser := options.Browser
	if browser == nil {
		browser = SystemBrowserOpener{}
	}
	credentials := options.Credentials
	if credentials == nil {
		credentials = KeyringStorage{}
	}
	manager := &Manager{
		id:          nextManagerID.Add(1),
		logger:      options.Logger,
		connectGate: make(chan struct{}, 1),
		generations: make(map[string]uint64),
		connecting:  make(map[string]context.CancelFunc),
		workspace:   options.Workspace, stateFile: filepath.Join(options.StateDir, "mcp-enabled.json"),
		restoreEnabled: options.RestoreEnabled, restoreEngramByDefault: options.restoreEngramByDefault,
		servers: projectconfig.CloneMCPServers(options.Servers), replaceTools: options.ReplaceTools,
		replaceToolOverrides: options.ReplaceToolOverrides, limits: options.Limits,
		onOverrideChange: options.OnOverrideChange, retrying: make(map[string]context.CancelFunc),
		interact: options.RequestInteraction, browser: browser, credentials: credentials, enabled: make(map[string]bool),
		instances: make(map[string]*serverInstance), errors: make(map[string]string),
	}
	if manager.restoreEnabled {
		if err := manager.readEnabled(); err != nil {
			return nil, err
		}
	}
	return manager, nil
}

func (manager *Manager) toolSource(serverName string) string {
	return fmt.Sprintf("mcp/%d/%s", manager.id, serverName)
}

func (manager *Manager) RestoreEnabled() []error {
	manager.mu.Lock()
	names := make([]string, 0, len(manager.enabled))
	for name, enabled := range manager.enabled {
		if enabled {
			names = append(names, name)
		}
	}
	manager.mu.Unlock()
	sort.Strings(names)
	var failures []error
	for _, name := range names {
		if err := manager.activate(name, false, false); err != nil {
			failures = append(failures, fmt.Errorf("restore MCP server %q: %w", name, err))
		}
	}
	return failures
}

func (manager *Manager) Enable(name string) error {
	if err := manager.activate(name, true, true); err != nil {
		manager.mu.Lock()
		_, retrying := manager.retrying[name]
		manager.mu.Unlock()
		if retrying {
			if persistErr := manager.persistEnabled(name, true); persistErr != nil {
				return errors.Join(err, persistErr, manager.Disable(name))
			}
			return fmt.Errorf("%w (using built-in tools while MCP reconnects)", err)
		}
		return err
	}
	if err := manager.persistEnabled(name, true); err != nil {
		return errors.Join(err, manager.Disable(name))
	}
	return nil
}

func (manager *Manager) Disable(name string) error {
	manager.mu.Lock()
	manager.generations[name]++
	wasEnabled := manager.enabled[name]
	manager.stopRetryLocked(name)
	if cancel := manager.connecting[name]; cancel != nil {
		cancel()
	}
	instance := manager.instances[name]
	manager.cancelHostOperationsLocked(instance)
	delete(manager.instances, name)
	delete(manager.enabled, name)
	delete(manager.errors, name)
	manager.unregister(name, instance)
	if wasEnabled {
		manager.reportOverrideLocked(name, manager.servers[name], "builtin", "disabled")
	}
	manager.mu.Unlock()
	var closeErr error
	if instance != nil {
		instance.hostOperationsWG.Wait()
		closeErr = instance.client.Close()
	}
	return errors.Join(closeErr, manager.persistEnabled(name, false))
}

func normalizeLimits(limits Limits) Limits {
	if limits.MaxBinaryBlocks <= 0 {
		limits.MaxBinaryBlocks = 5
	}
	if limits.MaxFileBytes <= 0 {
		limits.MaxFileBytes = 10 << 20
	}
	if limits.MaxTotalBytes <= 0 {
		limits.MaxTotalBytes = 20 << 20
	}
	return limits
}

// SetLimits updates MCP binary/attachment limits without restarting connected servers.
func (manager *Manager) SetLimits(limits Limits) {
	if manager == nil {
		return
	}
	limits = normalizeLimits(limits)
	manager.mu.Lock()
	if !manager.closed {
		manager.limits = limits
	}
	manager.mu.Unlock()
}

// UpdateServers incrementally applies updated MCP server definitions and attachment
// limits, leaving unchanged connected servers online.
func (manager *Manager) UpdateServers(servers map[string]projectconfig.MCPServerConfig, limits Limits) []error {
	if manager == nil {
		return nil
	}
	limits = normalizeLimits(limits)
	if err := projectconfig.ValidateMCPServers(servers); err != nil {
		return []error{err}
	}
	for _, server := range servers {
		if len(server.ToolOverrides) > 0 && manager.replaceToolOverrides == nil {
			return []error{errors.New("MCP manager requires a built-in tool override registry")}
		}
	}
	nextServers := projectconfig.CloneMCPServers(servers)

	manager.mu.Lock()
	if manager.closed {
		manager.mu.Unlock()
		return []error{errors.New("MCP manager is closed")}
	}
	manager.limits = limits

	affected := make(map[string]bool)
	for name, oldCfg := range manager.servers {
		newCfg, exists := nextServers[name]
		if !exists || !reflect.DeepEqual(oldCfg, newCfg) {
			affected[name] = true
		}
	}
	for name := range manager.instances {
		if _, exists := nextServers[name]; !exists {
			affected[name] = true
		}
	}

	var toClose []*serverInstance
	var toReconnect []string
	for name := range affected {
		manager.generations[name]++
		manager.stopRetryLocked(name)
		if cancel := manager.connecting[name]; cancel != nil {
			cancel()
		}
		if inst := manager.instances[name]; inst != nil {
			manager.cancelHostOperationsLocked(inst)
			delete(manager.instances, name)
			manager.unregister(name, inst)
			toClose = append(toClose, inst)
			if _, exists := nextServers[name]; exists && manager.enabled[name] {
				toReconnect = append(toReconnect, name)
			}
		} else if _, exists := nextServers[name]; exists && manager.enabled[name] {
			toReconnect = append(toReconnect, name)
		}
		if _, exists := nextServers[name]; !exists {
			delete(manager.enabled, name)
			delete(manager.errors, name)
		} else {
			delete(manager.errors, name)
		}
	}
	manager.servers = nextServers
	manager.mu.Unlock()

	for _, inst := range toClose {
		inst.hostOperationsWG.Wait()
		_ = inst.client.Close()
	}
	sort.Strings(toReconnect)
	var failures []error
	for _, name := range toReconnect {
		if err := manager.activate(name, true, false); err != nil {
			failures = append(failures, fmt.Errorf("reconnect MCP server %q: %w", name, err))
		}
	}
	return failures
}

func (manager *Manager) persistEnabled(name string, enabled bool) error {
	if !manager.restoreEnabled {
		return nil
	}
	return manager.writeEnabled(name, enabled)
}

func (manager *Manager) List() []ServerStatus {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	names := make([]string, 0, len(manager.servers))
	for name := range manager.servers {
		names = append(names, name)
	}
	sort.Strings(names)
	result := make([]ServerStatus, 0, len(names))
	for _, name := range names {
		config := manager.servers[name]
		instance := manager.instances[name]
		connected := instance != nil && !instance.retiring
		if stdio, ok := instanceClient(instance).(*stdioTransport); ok {
			connected = connected && stdio.Alive()
		}
		status := ServerStatus{Name: name, Transport: config.Transport, Enabled: manager.enabled[name],
			Connected: connected, LastError: manager.errors[name]}
		if len(config.ToolOverrides) > 0 {
			status.OverrideImplementation = "builtin"
			if instance != nil {
				status.OverrideImplementation = "mcp"
			}
			_, status.Retrying = manager.retrying[name]
		}
		if config.Transport == projectconfig.MCPTransportStreamableHTTP {
			status.Endpoint = safeEndpoint(config.URL)
		} else {
			status.Command = filepath.Base(config.Command)
		}
		if instance != nil {
			status.ToolCount = len(instance.tools)
		}
		result = append(result, status)
	}
	return result
}

func safeEndpoint(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return ""
	}
	parsed.User = nil
	parsed.RawQuery, parsed.Fragment = "", ""
	return parsed.String()
}

// Close stops admission once. A deadline limits waiting, not cleanup ownership.
func (manager *Manager) Close(ctx context.Context) error {
	if ctx == nil {
		return errors.New("context is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	manager.mu.Lock()
	if manager.closeDone == nil {
		manager.closed = true
		manager.closeDone = make(chan struct{})
		for name := range manager.retrying {
			manager.stopRetryLocked(name)
		}
		for _, cancel := range manager.connecting {
			cancel()
		}
		instances := make([]*serverInstance, 0, len(manager.instances))
		for name, instance := range manager.instances {
			instances = append(instances, instance)
			manager.cancelHostOperationsLocked(instance)
			manager.unregister(name, instance)
		}
		go manager.finishClose(instances)
	}
	done := manager.closeDone
	manager.mu.Unlock()
	select {
	case <-done:
		return manager.closeErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (manager *Manager) finishClose(instances []*serverInstance) {
	// A connection can own a detached old transport while reconnecting. Join
	// that handoff too, after closing admission and cancelling its context.
	if manager.connectGate != nil {
		manager.connectGate <- struct{}{}
	}
	var failures []error
	for _, instance := range instances {
		instance.hostOperationsWG.Wait()
		if err := instance.client.Close(); err != nil {
			failures = append(failures, err)
		}
	}
	// Workers may be waiting to acquire connectGate, so release it first.
	if manager.connectGate != nil {
		<-manager.connectGate
	}
	manager.background.Wait()
	manager.mu.Lock()
	manager.instances = make(map[string]*serverInstance)
	manager.closeErr = errors.Join(failures...)
	close(manager.closeDone)
	manager.mu.Unlock()
}

func (manager *Manager) cancelHostOperationsLocked(instance *serverInstance) {
	if instance == nil {
		return
	}
	for _, cancel := range instance.hostOperations {
		cancel(ErrServerLifecycleChanged)
	}
}
