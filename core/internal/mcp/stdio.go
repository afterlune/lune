package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	projectconfig "github.com/afterlune/lune/core/internal/config"
)

const (
	stdioDrainTimeout = time.Second
	stdioExitGrace    = 1500 * time.Millisecond
	stdioCloseTimeout = 3 * time.Second
	stdioStderrLimit  = 8 * 1024
)

type stderrBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (b *stderrBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if len(b.buf) > stdioStderrLimit {
		b.buf = append([]byte(nil), b.buf[len(b.buf)-stdioStderrLimit:]...)
	}
	return len(p), nil
}

func (b *stderrBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(string(b.buf))
}

type stdioResult struct {
	data json.RawMessage
	err  error
}

type stdioWrite struct {
	id   uint64
	body []byte
	ctx  context.Context
}

type stdioTransport struct {
	cmd            *exec.Cmd
	stdin          io.WriteCloser
	stdout         io.ReadCloser
	stderr         *stderrBuffer
	mu             sync.Mutex
	pending        map[uint64]chan stdioResult
	terminalErr    error
	sequence       atomic.Uint64
	writes         chan stdioWrite
	closed         chan struct{}
	readerDone     chan struct{}
	writerDone     chan struct{}
	processDone    chan struct{}
	waitErr        error
	closeOnce      sync.Once
	closeDone      chan struct{}
	closeErr       error
	notifyMu       sync.RWMutex
	onNotification func(string)
}

func startStdio(config projectconfig.MCPServerConfig, workspace string) (*stdioTransport, error) {
	stderr := &stderrBuffer{}
	command := resolveStdioCommand(config.Command)
	cmd := exec.Command(command, config.Args...)
	cmd.Dir = workspace
	cmd.Env = mergeEnvironment(mcpBaseEnvironment(config.InheritEnv), config.Env)
	cmd.Stderr = stderr
	configureMCPProcess(cmd)
	stdout, output, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("open MCP stdio output: %w", err)
	}
	cmd.Stdout = output
	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = stdout.Close()
		_ = output.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = output.Close()
		return nil, fmt.Errorf("start MCP stdio server: %w", err)
	}
	_ = output.Close()
	client := &stdioTransport{
		cmd: cmd, stdin: stdin, stdout: stdout, stderr: stderr,
		pending: make(map[uint64]chan stdioResult), writes: make(chan stdioWrite),
		closed: make(chan struct{}), readerDone: make(chan struct{}), writerDone: make(chan struct{}),
		processDone: make(chan struct{}), closeDone: make(chan struct{}),
	}
	go client.readLoop()
	go client.writeLoop()
	go client.waitProcess()
	return client, nil
}

func (client *stdioTransport) SetProtocolVersion(string) {}

func (client *stdioTransport) SetNotificationHandler(handler func(string)) {
	client.notifyMu.Lock()
	client.onNotification = handler
	client.notifyMu.Unlock()
}

func (client *stdioTransport) emitNotification(method string) {
	client.notifyMu.RLock()
	handler := client.onNotification
	client.notifyMu.RUnlock()
	if handler != nil && method != "" {
		handler(method)
	}
}

func (client *stdioTransport) RecentStderr() string {
	if client == nil || client.stderr == nil {
		return ""
	}
	return client.stderr.String()
}

func (client *stdioTransport) Alive() bool {
	if client == nil {
		return false
	}
	select {
	case <-client.closed:
		return false
	default:
	}
	select {
	case <-client.processDone:
		return false
	default:
		return true
	}
}

// complete removes a request before publishing its one and only result.
func (client *stdioTransport) complete(id uint64, result stdioResult) {
	client.mu.Lock()
	defer client.mu.Unlock()
	if pending := client.pending[id]; pending != nil {
		delete(client.pending, id)
		pending <- result
	}
}

func (client *stdioTransport) stop(err error) {
	client.mu.Lock()
	defer client.mu.Unlock()
	if client.terminalErr != nil {
		return
	}
	client.terminalErr = err
	close(client.closed)
	for id, pending := range client.pending {
		delete(client.pending, id)
		pending <- stdioResult{err: err}
	}
}

func (client *stdioTransport) readLoop() {
	defer close(client.readerDone)
	scanner := bufio.NewScanner(client.stdout)
	scanner.Buffer(make([]byte, 64*1024), 32<<20)
	for scanner.Scan() {
		var message rpcResponse
		if json.Unmarshal(scanner.Bytes(), &message) != nil {
			continue
		}
		if len(message.ID) == 0 {
			if message.Method != "" {
				client.emitNotification(message.Method)
			}
			continue
		}
		var id uint64
		if json.Unmarshal(message.ID, &id) != nil {
			continue
		}
		data, err := responseResult(message)
		client.complete(id, stdioResult{data: data, err: err})
	}
	err := errors.New("MCP stdio server closed its output")
	if scanner.Err() != nil {
		err = fmt.Errorf("read MCP stdio output: %w", scanner.Err())
	}
	if stderrText := client.RecentStderr(); stderrText != "" {
		if len(stderrText) > 512 {
			stderrText = "..." + stderrText[len(stderrText)-512:]
		}
		err = fmt.Errorf("%w (stderr: %s)", err, stderrText)
	}
	client.stop(err)
	go client.Close()
}

func (client *stdioTransport) writeLoop() {
	defer close(client.writerDone)
	for {
		select {
		case <-client.closed:
			return
		case job := <-client.writes:
			if err := job.ctx.Err(); err != nil {
				if job.id != 0 {
					client.complete(job.id, stdioResult{err: err})
				}
				continue
			}
			if job.id != 0 {
				client.mu.Lock()
				active := client.pending[job.id] != nil && client.terminalErr == nil
				client.mu.Unlock()
				if !active {
					continue
				}
			}
			if _, err := client.stdin.Write(job.body); err != nil {
				client.stop(fmt.Errorf("write MCP stdio request: %w", err))
				go client.Close()
				return
			}
		}
	}
}

func (client *stdioTransport) waitProcess() {
	client.waitErr = client.cmd.Wait()
	close(client.processDone)
	// Wait never owns stdout: let the reader deliver buffered final responses.
	timer := time.NewTimer(stdioDrainTimeout)
	defer timer.Stop()
	select {
	case <-client.readerDone:
	case <-timer.C:
		_ = client.stdout.Close()
	}
}

func (client *stdioTransport) Request(ctx context.Context, method string, params map[string]any, _ string, _ []headerBinding) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id := client.sequence.Add(1)
	body, err := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: requestParams(maps.Clone(params))})
	if err != nil {
		return nil, err
	}
	pending := make(chan stdioResult, 1)
	client.mu.Lock()
	if !client.Alive() {
		client.mu.Unlock()
		return nil, errors.New("MCP stdio server is not running")
	}
	client.pending[id] = pending
	client.mu.Unlock()
	select {
	case client.writes <- stdioWrite{id: id, body: append(body, '\n'), ctx: ctx}:
	case result := <-pending:
		return result.data, result.err
	case <-ctx.Done():
		client.complete(id, stdioResult{err: ctx.Err()})
	case <-client.closed:
	}
	select {
	case result := <-pending:
		return result.data, result.err
	case <-ctx.Done():
		client.complete(id, stdioResult{err: ctx.Err()})
		result := <-pending
		return result.data, result.err
	}
}

func (client *stdioTransport) Notify(ctx context.Context, method string, params map[string]any) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	body, err := json.Marshal(rpcNotification{JSONRPC: "2.0", Method: method, Params: maps.Clone(params)})
	if err != nil {
		return err
	}
	client.mu.Lock()
	alive := client.Alive()
	client.mu.Unlock()
	if !alive {
		return errors.New("MCP stdio server is not running")
	}
	select {
	case client.writes <- stdioWrite{id: 0, body: append(body, '\n'), ctx: ctx}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-client.closed:
		return errors.New("MCP stdio transport is closed")
	}
}

func (client *stdioTransport) Close() error {
	return client.closeContext(context.Background())
}

func (client *stdioTransport) closeContext(ctx context.Context) error {
	if client == nil {
		return nil
	}
	client.closeOnce.Do(func() { go client.shutdown() })
	select {
	case <-client.closeDone:
		return client.closeErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func waitUntil(done <-chan struct{}, deadline time.Time) bool {
	select {
	case <-done:
		return true
	default:
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

func (client *stdioTransport) shutdown() {
	defer close(client.closeDone)
	deadline := time.Now().Add(stdioCloseTimeout)
	client.stop(errors.New("MCP stdio transport is closed"))
	_ = client.stdin.Close()
	forced := false
	if !waitUntil(client.processDone, time.Now().Add(stdioExitGrace)) {
		forced = true
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		err := terminateMCPProcess(ctx, client.cmd)
		cancel()
		if err != nil && !errors.Is(err, os.ErrProcessDone) {
			client.closeErr = err
		}
	}
	processExited := waitUntil(client.processDone, deadline)
	if !processExited {
		client.closeErr = errors.Join(client.closeErr, errors.New("MCP stdio process did not exit within shutdown deadline"))
	} else if !forced {
		client.closeErr = errors.Join(client.closeErr, client.waitErr)
	}
	drainDeadline := time.Now().Add(stdioDrainTimeout)
	if deadline.Before(drainDeadline) {
		drainDeadline = deadline
	}
	if !waitUntil(client.readerDone, drainDeadline) || !processExited {
		_ = client.stdout.Close()
	}
	if !waitUntil(client.readerDone, deadline) || !waitUntil(client.writerDone, deadline) {
		client.closeErr = errors.Join(client.closeErr, errors.New("MCP stdio I/O did not stop within shutdown deadline"))
	}
}

func mergeEnvironment(parent []string, overrides map[string]string) []string {
	merged := make(map[string]string, len(parent)+len(overrides))
	for _, entry := range parent {
		if key, value, ok := strings.Cut(entry, "="); ok {
			merged[key] = value
		}
	}
	for key, value := range overrides {
		for existing := range merged {
			if strings.EqualFold(existing, key) {
				delete(merged, existing)
			}
		}
		merged[key] = value
	}
	keys := make([]string, 0, len(merged))
	for key := range merged {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	result := make([]string, 0, len(merged))
	for _, key := range keys {
		result = append(result, key+"="+merged[key])
	}
	return result
}

func mcpBaseEnvironment(inheritNames []string) []string {
	allowed := []string{
		"PATH", "HOME", "TMPDIR", "TMP", "TEMP", "LANG", "LC_ALL",
		"SystemRoot", "WINDIR", "ComSpec", "PATHEXT", "USERPROFILE",
		"HOMEDRIVE", "HOMEPATH", "APPDATA", "LOCALAPPDATA", "ProgramFiles",
		"ProgramW6432", "ProgramFiles(x86)",
	}
	allowed = append(allowed, inheritNames...)
	values := make(map[string]string, len(allowed))
	for _, key := range allowed {
		if value, exists := lookupEnvironment(key); exists {
			values[key] = value
		}
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	environment := make([]string, 0, len(keys))
	for _, key := range keys {
		environment = append(environment, key+"="+values[key])
	}
	return environment
}

func lookupEnvironment(name string) (string, bool) {
	if value, exists := os.LookupEnv(name); exists {
		return value, true
	}
	// Windows environment names are case-insensitive. Match the inherited
	// process block when os.LookupEnv does not recognize the requested case.
	if runtime.GOOS != "windows" {
		return "", false
	}
	for _, entry := range os.Environ() {
		key, value, ok := strings.Cut(entry, "=")
		if ok && strings.EqualFold(key, name) {
			return value, true
		}
	}
	return "", false
}

func resolveStdioCommand(command string) string {
	if _, err := exec.LookPath(command); err == nil {
		return command
	}
	if command == "engram" {
		candidates := []string{
			filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs", "lune", "bin", "engram.exe"),
			filepath.Join(os.Getenv("GOBIN"), "engram.exe"),
			filepath.Join(os.Getenv("GOPATH"), "bin", "engram.exe"),
			filepath.Join(os.Getenv("USERPROFILE"), "go", "bin", "engram.exe"),
			filepath.Join(os.Getenv("HOME"), "go", "bin", "engram"),
			filepath.Join("/usr/local/bin", "engram"),
		}
		for _, candidate := range candidates {
			if candidate != "" {
				if fi, err := os.Stat(candidate); err == nil && !fi.IsDir() {
					return candidate
				}
			}
		}
	}
	return command
}
