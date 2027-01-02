package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	modeladapters "github.com/afterlune/lune/app/adapters/model"
	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	"github.com/afterlune/lune/app/extensions/rpc/rpcserver"
	sandboxexec "github.com/afterlune/lune/app/extensions/sandbox/executor"
	workspacefs "github.com/afterlune/lune/app/extensions/workspace"

	"github.com/afterlune/lune/app/internal/bootstrap"
	core "github.com/afterlune/lune/app/internal/host"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		slog.Error("lune-core stopped", "error", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: lune-core <stdio|serve|validate-config|device-receipt> [options]")
	}
	mode := args[0]
	if mode == "device-receipt" {
		return signObservation(args[1:], os.Stdin, os.Stdout)
	}
	if mode == "validate-config" {
		if len(args) != 1 {
			return errors.New("usage: lune-core validate-config < configuration.json")
		}
		return validateConfig(os.Stdin)
	}
	flags := flag.NewFlagSet("lune-core "+mode, flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	configStdin := flags.Bool("config-stdin", false, "read the initial project configuration from the stdio pipe")
	configFile := flags.String("config", "", "explicit project configuration file (required for serve)")
	workspace := flags.String("workspace", "", "workspace opened by Core")
	stateDir := flags.String("state-dir", "", "Core state directory")
	helperPath := flags.String("sandbox-helper", "", "path to lune-sandbox helper")
	listen := flags.String("listen", "127.0.0.1:18092", "HTTPS listener address for WSS clients")
	tlsCert := flags.String("tls-cert", "", "TLS certificate PEM file")
	tlsKey := flags.String("tls-key", "", "TLS private key PEM file")
	deviceName := flags.String("device-id", "", "optional paired device label for artifact checks (serve only)")
	deviceKey := flags.String("device-public-key", "", "paired device's Ed25519 public key, PKIX PEM (requires --device-id and --workspace)")
	tokenFile := flags.String("token-file", "", "file containing the remote Bearer token")
	webOrigins := flags.String("web-origins", "", "comma-separated exact browser origins allowed to connect")
	permissionModeFlag := flags.String("permission-mode", string(core.PermissionWorkspace), "initial tool permission mode (read-only, workspace, full-access)")
	maxPermissionModeFlag := flags.String("max-permission-mode", "", "optional maximum permission mode allowed over RPC")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	initialPerm, err := parsePermissionFlag(*permissionModeFlag)
	if err != nil {
		return err
	}
	maxDefault := core.PermissionMode("")
	if mode == "serve" {
		maxDefault = initialPerm
	}
	maxPerm, err := parseMaxPermissionMode(initialPerm, *maxPermissionModeFlag, maxDefault)
	if err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(flags.Args(), " "))
	}
	if mode != "stdio" && mode != "serve" {
		return fmt.Errorf("unknown mode %q, expected stdio or serve", mode)
	}
	paired := *deviceKey != "" || *deviceName != ""
	if paired && (mode != "serve" || *deviceKey == "" || *deviceName == "" || *workspace == "") {
		return errors.New("device pairing requires serve, --workspace, --device-id and --device-public-key")
	}
	if mode == "stdio" && (flags.Lookup("listen").Value.String() != "127.0.0.1:18092" || *tlsCert != "" || *tlsKey != "" || *tokenFile != "" || *webOrigins != "") {
		return errors.New("serve options cannot be used with stdio")
	}
	if mode == "stdio" && *configFile != "" {
		return errors.New("--config requires serve mode; use --config-stdin with stdio")
	}
	if mode != "stdio" && *configStdin {
		return errors.New("--config-stdin requires stdio mode")
	}
	if *workspace != "" && *stateDir != "" {
		return errors.New("--state-dir cannot be combined with --workspace; workspace state is kept under the Lune user data directory")
	}
	if mode == "serve" && strings.TrimSpace(*configFile) == "" {
		return errors.New("serve requires an explicit --config <path>")
	}
	allowedOrigins, err := parseWebOrigins(*webOrigins)
	if err != nil {
		return err
	}

	var token string
	if mode == "serve" {
		if *tlsCert == "" || *tlsKey == "" || *tokenFile == "" {
			return errors.New("serve requires --tls-cert, --tls-key, and --token-file")
		}
		data, err := os.ReadFile(*tokenFile)
		if err != nil {
			return fmt.Errorf("read token file: %w", err)
		}
		token = strings.TrimSpace(string(data))
		if token == "" {
			return errors.New("token file is empty")
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var projectConfig *core.ProjectConfig
	var input io.ReadCloser
	if mode == "serve" {
		projectConfig, err = loadServeProjectConfig(*configFile)
		if err != nil {
			return err
		}
	}
	if *configStdin {
		pipe, err := runtimePipe(os.Stdin)
		if err != nil {
			return fmt.Errorf("open configuration pipe: %w", err)
		}
		defer pipe.Close()
		cancelRead := context.AfterFunc(ctx, func() { _ = pipe.Close() })
		projectConfig, input, err = readStartupConfig(pipe)
		cancelRead()
		if err != nil {
			return err
		}
	}
	effectiveStateDir := *stateDir
	if *workspace != "" {
		effectiveStateDir, err = workspacefs.StateDir(*workspace)
		if err != nil {
			return err
		}
	}
	var sqlStore *sqlite.Store
	cfg := core.Config{
		DurableRecovery: true, PermissionCeiling: maxPerm,
		Workspace: *workspace, StateDir: effectiveStateDir,
		ExclusiveState: true, ProjectConfig: projectConfig,
		ProtocolAdapters: modeladapters.Adapters(),
		CommandExecutor:  sandboxexec.SandboxedCommandExecutor{HelperPath: *helperPath},
		Require:          map[string][]core.Capability{"exec.command": {"sandbox-policy"}},
	}
	if paired {
		registration, err := pairedDevice(*deviceName, *workspace, *deviceKey)
		if err != nil {
			return err
		}
		cfg.Tools = append(cfg.Tools, registration)
	}
	if effectiveStateDir != "" {
		sqlStore, err = sqlite.Open(ctx, effectiveStateDir, sqlite.Options{Exclusive: true})
		if err != nil {
			return err
		}
		cfg.StateDir = sqlStore.StateDir()
		cfg.SessionStore = sqlStore.Session()
		cfg.WorkspaceCoordinator = sqlStore
		cfg.LeaseGuard = sqlStore
		cfg.ShutdownHooks = append(cfg.ShutdownHooks, sqlStore.ShutdownHook())
	}
	client, err := bootstrap.New(bootstrap.Config{Config: cfg, SandboxHelperPath: *helperPath})
	if err != nil {
		if sqlStore != nil {
			_ = sqlStore.Close()
		}
		return err
	}
	if err := client.SetPermissionMode(initialPerm); err != nil {
		_ = client.Close(context.Background())
		return err
	}
	service, err := rpcserver.NewWithOptions(client.Core, token, rpcserver.ServerOptions{
		AllowedOrigins:    allowedOrigins,
		MaxPermissionMode: maxPerm,
		MCP:               client,
		Commands:          client,
		AskUser:           client,
		Goals:             client,
	})
	if err != nil {
		_ = client.Close(context.Background())
		return err
	}
	if err := client.RestorePendingWork(ctx); err != nil {
		_ = client.Shutdown(context.Background())
		return err
	}
	var serveErr error
	if mode == "stdio" {
		serveErr = serveStdio(ctx, service, input)
	} else {
		serveErr = serveHTTPS(ctx, service, *listen, *tlsCert, *tlsKey)
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	closeErr := client.Shutdown(shutdownCtx)
	return errors.Join(serveErr, closeErr)
}

func loadServeProjectConfig(path string) (*core.ProjectConfig, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("serve requires an explicit --config <path>")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("load explicit serve config: %w", err)
	}
	project := core.DefaultProjectConfig()
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&project); err != nil {
		return nil, fmt.Errorf("parse explicit serve config: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, errors.New("parse explicit serve config: expected one JSON object")
	}
	if err := project.Validate(); err != nil {
		return nil, fmt.Errorf("invalid explicit serve config: %w", err)
	}
	if err := bootstrap.ValidateProjectExtensions(project); err != nil {
		return nil, fmt.Errorf("invalid explicit serve extensions: %w", err)
	}
	return &project, nil
}

func parseMaxPermissionMode(initial core.PermissionMode, raw string, defaultMode core.PermissionMode) (core.PermissionMode, error) {
	if strings.TrimSpace(raw) == "" {
		return defaultMode, nil
	}
	maxMode, err := parsePermissionFlag(raw)
	if err != nil {
		return "", err
	}
	if permissionModeOrder(initial) > permissionModeOrder(maxMode) {
		return "", fmt.Errorf("initial permission mode %q exceeds --max-permission-mode %q", initial, maxMode)
	}
	return maxMode, nil
}

func parseWebOrigins(value string) ([]string, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	var origins []string
	for _, item := range strings.Split(value, ",") {
		origin := strings.TrimSpace(item)
		parsed, err := url.Parse(origin)
		if origin == "" || err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" ||
			parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" || strings.Contains(origin, "*") {
			return nil, fmt.Errorf("invalid web origin %q: provide an exact http:// or https:// origin", origin)
		}
		origins = append(origins, origin)
	}
	return origins, nil
}

func serveHTTPS(ctx context.Context, service *rpcserver.Server, address, certificate, key string) error {
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	return serveHTTPSListener(ctx, service, listener, certificate, key)
}

func serveHTTPSListener(ctx context.Context, service *rpcserver.Server, listener net.Listener, certificate, key string) error {
	server := &http.Server{
		Addr: listener.Addr().String(), Handler: service,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       90 * time.Second,
	}
	result := make(chan error, 1)
	go func() {
		err := server.ServeTLS(listener, certificate, key)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		result <- err
	}()
	select {
	case err := <-result:
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return errors.Join(err, service.Shutdown(shutdownCtx))
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		connectionErr := service.Shutdown(shutdownCtx)
		// All RPC work uses upgraded connections and was joined above.
		// Remaining HTTP connections can still be waiting for a TLS header.
		shutdownErr := server.Close()
		serveErr := <-result
		return errors.Join(connectionErr, shutdownErr, serveErr)
	}
}

func serveStdio(ctx context.Context, service *rpcserver.Server, input io.ReadCloser) error {
	if input == nil {
		var err error
		input, err = runtimePipe(os.Stdin)
		if err != nil {
			return fmt.Errorf("open IPC input: %w", err)
		}
	}
	output, err := runtimePipe(os.Stdout)
	if err != nil {
		_ = input.Close()
		return fmt.Errorf("open IPC output: %w", err)
	}
	return service.ServeStdio(ctx, input, output)
}

func permissionModeOrder(mode core.PermissionMode) int {
	switch mode {
	case core.PermissionReadOnly:
		return 0
	case core.PermissionWorkspace:
		return 1
	case core.PermissionFullAccess:
		return 2
	default:
		return -1
	}
}

func parsePermissionFlag(raw string) (core.PermissionMode, error) {
	mode := core.PermissionMode(strings.TrimSpace(strings.ToLower(raw)))
	if permissionModeOrder(mode) < 0 {
		return "", fmt.Errorf("unknown permission mode %q (use read-only, workspace, full-access)", raw)
	}
	return mode, nil
}
