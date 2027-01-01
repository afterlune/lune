package rpcserver

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"github.com/afterlune/lune/app/extensions/workflow/analysis"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/afterlune/lune/app/extensions/mcp"
	"github.com/afterlune/lune/app/extensions/workflow/askuser"
	"github.com/afterlune/lune/app/extensions/workflow/goals"
	"github.com/afterlune/lune/app/extensions/workflow/plan"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/coder/websocket"
)

const MaxMessageBytes = 32 << 20
const maxSubscriptionsPerConnection = 16
const maxConnections = 256

const WebSocketSubprotocol = "lune-core.jsonrpc.v1"
const browserAuthSubprotocolPrefix = "lune-core-auth."

// MCPController exposes externalized MCP management and prompt/resource access
// to the RPC server without requiring Core to own MCP.
type MCPController interface {
	MCPServers() []mcp.ServerStatus
	EnableMCPServer(string) error
	DisableMCPServer(string) error
	ListMCPPrompts(context.Context, *core.SessionRuntime, string) ([]mcp.Prompt, error)
	GetMCPPrompt(context.Context, *core.SessionRuntime, string, string, map[string]string) (mcp.PromptResult, error)
	ListMCPResources(context.Context, *core.SessionRuntime, string) ([]mcp.Resource, error)
	ListMCPResourceTemplates(context.Context, *core.SessionRuntime, string) ([]mcp.ResourceTemplate, error)
	ReadMCPResource(context.Context, *core.SessionRuntime, string, string) (*model.ResponseInput, error)
}

// MCPInteractionController exposes live-only (non-durable) MCP user
// interaction management to the RPC server.
type MCPInteractionController interface {
	SetMCPInteractionAvailable(sessionID string, available bool)
	PendingMCPInteractions(sessionID string) []mcp.InteractionRequest
	ResolveMCPInteraction(sessionID, id string, response json.RawMessage) error
}

// CommandController exposes externalized background/foreground command
// inspection and control to the RPC server.
type CommandController interface {
	analysis.Commands
	ListCommands(ctx context.Context, sessionID string) ([]core.CommandInfo, error)
	ReadCommand(ctx context.Context, sessionID, id string, opts core.CommandReadOptions) (core.CommandOutput, error)
	StopCommand(ctx context.Context, sessionID, id string) (core.CommandOutput, error)
}

// AskUserController exposes externalized ask_user draft persistence and
// resolution to the RPC server.
type AskUserController interface {
	WithQuestionDraft(ctx context.Context, sessionID string, req askuser.Request) askuser.Request
	ResolveUserQuestionWithPermissionLimit(ctx context.Context, sessionID string, answer askuser.Answer, limit core.PermissionMode) error
	SaveUserQuestionDraft(ctx context.Context, sessionID string, wait askuser.Answer, draft askuser.Draft) error
	SaveUserQuestionDraftPayload(ctx context.Context, sessionID string, wait askuser.Answer, payload []byte) error
}

type defaultAskUserController struct {
	core    *core.Core
	manager *askuser.Manager
}

func (d defaultAskUserController) WithQuestionDraft(ctx context.Context, sessionID string, req askuser.Request) askuser.Request {
	return d.manager.WithDraft(ctx, sessionID, req)
}

func (d defaultAskUserController) ResolveUserQuestionWithPermissionLimit(ctx context.Context, sessionID string, answer askuser.Answer, limit core.PermissionMode) error {
	return d.manager.Resolve(ctx, d.core, sessionID, answer, limit)
}

func (d defaultAskUserController) SaveUserQuestionDraft(ctx context.Context, sessionID string, wait askuser.Answer, draft askuser.Draft) error {
	return d.manager.SaveDraftChecked(ctx, d.core, sessionID, wait, draft)
}

func (d defaultAskUserController) SaveUserQuestionDraftPayload(ctx context.Context, sessionID string, wait askuser.Answer, payload []byte) error {
	return d.manager.SaveDraftPayloadChecked(ctx, d.core, sessionID, wait, payload)
}

// GoalController exposes externalized session goal operations to the RPC server.
type GoalController interface {
	GetGoal(ctx context.Context, sessionID string) (*goals.Goal, error)
	CreateGoal(ctx context.Context, sessionID string, options goals.CreateOptions) (*goals.Goal, error)
	EditGoal(ctx context.Context, sessionID, objective string) (*goals.Goal, error)
	PauseGoal(ctx context.Context, sessionID string) (*goals.Goal, error)
	ResumeGoal(ctx context.Context, sessionID string, opts ...goals.ResumeOptions) (*goals.Goal, error)
	SetGoalBudget(ctx context.Context, sessionID string, budget *int64) (*goals.Goal, error)
	ClearGoal(ctx context.Context, sessionID string) error
}

type defaultGoalController struct {
	manager *goals.Manager
}

func (d defaultGoalController) GetGoal(ctx context.Context, sessionID string) (*goals.Goal, error) {
	return d.manager.Get(ctx, sessionID)
}
func (d defaultGoalController) CreateGoal(ctx context.Context, sessionID string, options goals.CreateOptions) (*goals.Goal, error) {
	return d.manager.Create(ctx, sessionID, options)
}
func (d defaultGoalController) EditGoal(ctx context.Context, sessionID, objective string) (*goals.Goal, error) {
	return d.manager.Edit(ctx, sessionID, objective)
}
func (d defaultGoalController) PauseGoal(ctx context.Context, sessionID string) (*goals.Goal, error) {
	return d.manager.Pause(ctx, sessionID)
}
func (d defaultGoalController) ResumeGoal(ctx context.Context, sessionID string, opts ...goals.ResumeOptions) (*goals.Goal, error) {
	return d.manager.Resume(ctx, sessionID, opts...)
}
func (d defaultGoalController) SetGoalBudget(ctx context.Context, sessionID string, budget *int64) (*goals.Goal, error) {
	return d.manager.SetBudget(ctx, sessionID, budget)
}
func (d defaultGoalController) ClearGoal(ctx context.Context, sessionID string) error {
	return d.manager.Clear(ctx, sessionID)
}

// SessionPreferences is installed by a local interactive host only. No
// permission, credential or remote workspace preference crosses this boundary.
type SessionPreferences struct {
	Load        func() (core.SessionSettings, string, error)
	SelectModel func(profile string) error
	SetEffort   func(effort string) error
}

type ServerOptions struct {
	Preferences *SessionPreferences
	// AllowedOrigins adds browser origins allowed to connect cross-origin.
	// The WebSocket request host is always allowed.
	AllowedOrigins    []string
	MaxPermissionMode core.PermissionMode
	MCP               MCPController
	MCPInteractions   MCPInteractionController
	Commands          CommandController
	AskUser           AskUserController
	Goals             GoalController
}

type Server struct {
	preferences           *SessionPreferences
	core                  *core.Core
	mcp                   MCPController
	mcpInteractions       MCPInteractionController
	commands              CommandController
	askUser               AskUserController
	goals                 GoalController
	workspaceInfo         os.FileInfo
	token                 string
	origins               []string
	maxPermissionMode     core.PermissionMode
	initialPermissionMode core.PermissionMode
	// writeTimeout is set only by package tests; production uses the protocol
	// default below.
	writeTimeout time.Duration

	mu                  sync.Mutex
	closed              bool
	clients             map[*websocket.Conn]context.CancelFunc
	interactiveSessions map[string]int
	wg                  sync.WaitGroup
}

func New(client *core.Core, token string) (*Server, error) {
	return NewWithOptions(client, token, ServerOptions{})
}

func NewWithOptions(client *core.Core, token string, options ServerOptions) (*Server, error) {
	if client == nil {
		return nil, errors.New("core is required")
	}
	if p := options.Preferences; p != nil && (p.Load == nil || p.SelectModel == nil || p.SetEffort == nil) {
		return nil, errors.New("incomplete session preferences")
	}
	workspaceInfo, err := os.Stat(client.Workspace())
	if err != nil {
		return nil, err
	}
	initialPermissionMode := client.PermissionMode()
	maxPermissionMode := options.MaxPermissionMode
	if maxPermissionMode == "" {
		maxPermissionMode = initialPermissionMode
	}
	if _, ok := client.PermissionProvider().Resolve(string(maxPermissionMode)); !ok {
		return nil, errors.New("maximum permission mode is invalid")
	}
	initial, err := client.PermissionProvider().Restrict(string(initialPermissionMode), string(maxPermissionMode))
	if err != nil {
		return nil, err
	}
	initialPermissionMode = core.PermissionMode(initial)
	askUser := options.AskUser
	if askUser == nil {
		askUser = defaultAskUserController{core: client, manager: askuser.NewManager(client.DocumentStore())}
	}
	goalCtrl := options.Goals
	if goalCtrl == nil {
		goalCtrl = defaultGoalController{manager: goals.NewManager(client)}
	}
	mcpInteractions := options.MCPInteractions
	if mcpInteractions == nil {
		if ic, ok := options.MCP.(MCPInteractionController); ok {
			mcpInteractions = ic
		}
	}
	return &Server{
		preferences: options.Preferences, core: client, mcp: options.MCP, mcpInteractions: mcpInteractions, commands: options.Commands, askUser: askUser, goals: goalCtrl, workspaceInfo: workspaceInfo, token: strings.TrimSpace(token), origins: append([]string(nil), options.AllowedOrigins...), maxPermissionMode: maxPermissionMode, initialPermissionMode: initialPermissionMode,
		clients:             make(map[*websocket.Conn]context.CancelFunc),
		interactiveSessions: make(map[string]int),
	}, nil
}

func (s *Server) retainInteractiveSession(sessionID string) {
	if s == nil || sessionID == "" {
		return
	}
	s.mu.Lock()
	if s.interactiveSessions == nil {
		s.interactiveSessions = make(map[string]int)
	}
	s.interactiveSessions[sessionID]++
	first := s.interactiveSessions[sessionID] == 1
	s.mu.Unlock()
	if first && s.mcpInteractions != nil {
		s.mcpInteractions.SetMCPInteractionAvailable(sessionID, true)
	}
}

func (s *Server) releaseInteractiveSession(sessionID string) {
	if s == nil || sessionID == "" {
		return
	}
	s.mu.Lock()
	count := s.interactiveSessions[sessionID]
	last := count <= 1
	if last {
		delete(s.interactiveSessions, sessionID)
	} else {
		s.interactiveSessions[sessionID] = count - 1
	}
	s.mu.Unlock()
	if last && s.mcpInteractions != nil {
		s.mcpInteractions.SetMCPInteractionAvailable(sessionID, false)
	}
}

// ServeLocal dispatches messages in memory, using the same bounded queue,
// handlers, permission ceiling and subscription cleanup as remote sessions.
// Both channels are owned by the caller.
func (s *Server) ServeLocal(ctx context.Context, requests <-chan []byte, replies chan<- []byte) {
	c := newConnection(s, ctx)
	done := c.startWriter(func(ctx context.Context, data []byte) error {
		select {
		case replies <- data:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	defer func() { c.cancel(); c.join(); <-done }()
	for {
		select {
		case <-c.ctx.Done():
			return
		case data, ok := <-requests:
			if !ok || len(data) > MaxMessageBytes || !c.handleAsync(data) {
				return
			}
		}
	}
}

// ServeStdio owns the pipe endpoints until the connection is closed.
func (s *Server) ServeStdio(ctx context.Context, input io.ReadCloser, output io.WriteCloser) error {
	if ctx == nil || input == nil || output == nil {
		return errors.New("context, input, and output are required")
	}
	client := newConnection(s, ctx)
	pipesClosed := make(chan struct{})
	context.AfterFunc(client.ctx, func() {
		defer close(pipesClosed)
		_ = input.Close()
		_ = output.Close()
	})
	writerDone := client.startWriter(func(ctx context.Context, data []byte) error {
		// Closing the owned endpoints also interrupts a pipe without native
		// deadline support.
		stopTimeout := context.AfterFunc(ctx, client.cancel)
		defer stopTimeout()
		if _, err := output.Write(data); err != nil {
			return err
		}
		_, err := io.WriteString(output, "\n")
		return err
	})
	defer func() {
		client.cancel()
		client.join()
		<-writerDone
		<-pipesClosed
	}()
	reader := bufio.NewReaderSize(input, 64*1024)
	for {
		line, err := readLineLimited(reader, MaxMessageBytes)
		if err != nil {
			if client.ctx.Err() != nil || errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if !client.handleAsync(line) {
			return nil
		}
	}
}

func readLineLimited(reader *bufio.Reader, limit int) ([]byte, error) {
	var line []byte
	for {
		part, prefix, err := reader.ReadLine()
		if len(line)+len(part) > limit {
			return nil, errors.New("IPC message exceeds maximum size")
		}
		line = append(line, part...)
		if err != nil {
			if errors.Is(err, io.EOF) && len(line) > 0 {
				return line, nil
			}
			return nil, err
		}
		if !prefix {
			return line, nil
		}
	}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		http.Error(w, "server is shutting down", http.StatusServiceUnavailable)
		return
	}
	if r.URL.Path != "/v1/runtime" {
		http.NotFound(w, r)
		return
	}
	if s.token == "" {
		http.Error(w, "remote authentication is not configured", http.StatusServiceUnavailable)
		return
	}
	if !s.authorized(r) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="lune-core"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	s.mu.Lock()
	connectionLimitReached := len(s.clients) >= maxConnections
	s.mu.Unlock()
	if connectionLimitReached {
		http.Error(w, "connection limit reached", http.StatusServiceUnavailable)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols: []string{WebSocketSubprotocol}, OriginPatterns: s.origins,
	})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(MaxMessageBytes)
	client := newConnection(s, r.Context())
	defer client.cancel()
	s.mu.Lock()
	if s.closed || len(s.clients) >= maxConnections {
		s.mu.Unlock()
		return
	}
	s.clients[conn] = client.cancel
	s.wg.Add(1)
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.clients, conn)
		s.mu.Unlock()
		s.wg.Done()
	}()
	writerDone := client.startWriter(func(ctx context.Context, data []byte) error {
		return conn.Write(ctx, websocket.MessageText, data)
	})
	pingDone := make(chan struct{})
	go func() {
		defer close(pingDone)
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-client.ctx.Done():
				return
			case <-ticker.C:
				pingCtx, cancelPing := context.WithTimeout(client.ctx, s.writeDeadline())
				err := conn.Ping(pingCtx)
				cancelPing()
				if err != nil {
					client.cancel()
					return
				}
			}
		}
	}()
	for {
		messageType, message, err := conn.Read(client.ctx)
		if err != nil {
			break
		}
		if messageType == websocket.MessageText && !client.handleAsync(message) {
			break
		}
	}
	client.cancel()
	_ = conn.CloseNow()
	client.join()
	<-writerDone
	<-pingDone
}

func (s *Server) authorized(r *http.Request) bool {
	if s.token == "" {
		return false
	}
	provided := ""
	const bearerPrefix = "Bearer "
	if header := r.Header.Get("Authorization"); strings.HasPrefix(header, bearerPrefix) {
		provided = strings.TrimSpace(strings.TrimPrefix(header, bearerPrefix))
	}
	if len(provided) == len(s.token) && subtle.ConstantTimeCompare([]byte(provided), []byte(s.token)) == 1 {
		return true
	}
	for _, header := range r.Header.Values("Sec-WebSocket-Protocol") {
		for _, protocol := range strings.Split(header, ",") {
			protocol = strings.TrimSpace(protocol)
			if !strings.HasPrefix(protocol, browserAuthSubprotocolPrefix) {
				continue
			}
			encoded := strings.TrimPrefix(protocol, browserAuthSubprotocolPrefix)
			decoded, err := base64.RawURLEncoding.DecodeString(encoded)
			if err != nil || len(decoded) != len(s.token) {
				continue
			}
			if subtle.ConstantTimeCompare(decoded, []byte(s.token)) == 1 {
				return true
			}
		}
	}
	return false
}

// Shutdown stops admission and joins the handlers for upgraded connections.
func (s *Server) Shutdown(ctx context.Context) error {
	if ctx == nil {
		return errors.New("context is required")
	}
	s.mu.Lock()
	s.closed = true
	beginErr := s.core.BeginShutdown()
	for _, cancel := range s.clients {
		cancel()
	}
	s.mu.Unlock()
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return beginErr
	case <-ctx.Done():
		return errors.Join(beginErr, ctx.Err())
	}
}

type subscription struct {
	base    timelineBase // immutable once published under connection.mu
	cancel  context.CancelFunc
	runtime *core.SessionRuntime
	ready   chan struct{}
	done    chan struct{}
}

type subscriptionReady struct {
	result any
	ready  chan struct{}
}

type connection struct {
	server *Server
	ctx    context.Context
	cancel context.CancelFunc

	mu            sync.Mutex
	subscriptions map[string]*subscription
	requestWG     sync.WaitGroup
	eventWG       sync.WaitGroup

	sendMu      sync.Mutex
	sendQueue   chan []byte
	sending     int
	outstanding int
}

const maxSendMessages = 64
const writeTimeout = 5 * time.Second

func (s *Server) writeDeadline() time.Duration {
	if s != nil && s.writeTimeout > 0 {
		return s.writeTimeout
	}
	return writeTimeout
}

func newConnection(server *Server, parent context.Context) *connection {
	ctx, cancel := context.WithCancel(parent)
	return &connection{
		server: server, ctx: ctx, cancel: cancel,
		subscriptions: make(map[string]*subscription),
		sendQueue:     make(chan []byte, maxSendMessages),
	}
}

func (c *connection) startWriter(write func(context.Context, []byte) error) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-c.ctx.Done():
				return
			case data := <-c.sendQueue:
				if c.ctx.Err() != nil {
					return
				}
				ctx, cancel := context.WithTimeout(c.ctx, c.server.writeDeadline())
				err := write(ctx, data)
				cancel()
				c.sendMu.Lock()
				c.sending--
				c.outstanding -= len(data)
				c.sendMu.Unlock()
				if err != nil {
					c.cancel()
					return
				}
			}
		}
	}()
	return done
}

// send includes the in-flight message in both limits. Producers never block
// the reader or Core waiting for a client to consume its output.
func (c *connection) send(data []byte) error {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	if err := c.ctx.Err(); err != nil {
		return err
	}
	if c.sending == maxSendMessages || len(data) > MaxMessageBytes-c.outstanding {
		c.cancel()
		return errors.New("runtime connection send queue is full")
	}
	c.sending++
	c.outstanding += len(data)
	c.sendQueue <- data
	return nil
}

func (c *connection) handleAsync(message []byte) bool {
	if c.ctx.Err() != nil {
		return false
	}
	payload := append([]byte(nil), message...)
	c.requestWG.Add(1)
	go func() {
		defer c.requestWG.Done()
		c.handle(payload)
	}()
	return true
}

func (c *connection) join() {
	c.requestWG.Wait()
	c.closeSubscriptions()
}

func (c *connection) closeSubscriptions() {
	c.mu.Lock()
	subscriptions := make([]*subscription, 0, len(c.subscriptions))
	for _, sub := range c.subscriptions {
		subscriptions = append(subscriptions, sub)
		sub.cancel()
	}
	c.subscriptions = make(map[string]*subscription)
	c.mu.Unlock()
	for _, sub := range subscriptions {
		<-sub.done
		_ = sub.runtime.Close(context.Background())
	}
	c.eventWG.Wait()
}

func (c *connection) handle(data []byte) {
	var req request
	if !json.Valid(data) {
		c.respond(rawID(nil), nil, &rpcError{Code: -32700, Message: "parse error"})
		return
	}
	if err := json.Unmarshal(data, &req); err != nil {
		c.respond(rawID(nil), nil, &rpcError{Code: -32600, Message: "invalid request"})
		return
	}
	if req.JSONRPC != "2.0" || req.Method == "" || !validRequestID(req.ID) {
		c.respond(rawID(req.ID), nil, &rpcError{Code: -32600, Message: "invalid request"})
		return
	}
	if len(data) > MaxMessageBytes {
		c.respond(req.ID, nil, &rpcError{Code: -32600, Message: "request exceeds maximum size"})
		return
	}
	result, rpcErr := c.dispatch(req.Method, req.Params)
	ready, hasReady := result.(subscriptionReady)
	if len(req.ID) == 0 {
		if hasReady {
			close(ready.ready)
		}
		return
	}
	if hasReady {
		c.respond(req.ID, ready.result, rpcErr)
		close(ready.ready)
		return
	}
	c.respond(req.ID, result, rpcErr)
}

func validRequestID(id json.RawMessage) bool {
	if len(id) == 0 {
		return true
	}
	var value any
	decoder := json.NewDecoder(strings.NewReader(string(id)))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return false
	}
	switch value.(type) {
	case nil, string, json.Number:
		return true
	default:
		return false
	}
}

func (c *connection) respond(id json.RawMessage, result any, rpcErr *rpcError) {
	reply := response{JSONRPC: "2.0", ID: id}
	if rpcErr != nil {
		reply.Error = rpcErr
	} else {
		encoded, err := json.Marshal(result)
		if err != nil {
			reply.Error = &rpcError{Code: -32603, Message: "internal error"}
		} else {
			reply.Result = encoded
		}
	}
	data, err := json.Marshal(reply)
	if err == nil && len(data) > MaxMessageBytes {
		reply = response{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32002, Message: "response exceeds maximum size", Data: map[string]string{"code": "response_too_large"}}}
		data, err = json.Marshal(reply)
	}
	if err == nil {
		_ = c.send(data)
	}
}

func (c *connection) notify(method string, params any) error {
	data, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
	if err != nil {
		return err
	}
	return c.send(data)
}

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func rawID(id json.RawMessage) json.RawMessage {
	if len(id) == 0 {
		return json.RawMessage("null")
	}
	return id
}

func decodeParams(raw json.RawMessage, target any) *rpcError {
	if len(raw) == 0 {
		raw = []byte("{}")
	}
	if err := json.Unmarshal(raw, target); err != nil {
		return &rpcError{Code: -32602, Message: "invalid params", Data: err.Error()}
	}
	return nil
}

func (c *connection) withRuntime(ctx context.Context, sessionID string, action func(*core.SessionRuntime) (any, error)) (any, *rpcError) {
	return withSession(ctx, sessionID, c.server.core.OpenSessionRuntime, action)
}

// Opening a handle for inspection or control must not start queued work
// before the requested action. Submissions schedule their own drain.
func (c *connection) withDormantRuntime(ctx context.Context, sessionID string, action func(*core.SessionRuntime) (any, error)) (any, *rpcError) {
	return withSession(ctx, sessionID, c.server.core.OpenSessionRuntimeReadOnly, action)
}

func withSession(ctx context.Context, sessionID string, open func(context.Context, string) (*core.SessionRuntime, error), action func(*core.SessionRuntime) (any, error)) (any, *rpcError) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, &rpcError{Code: -32602, Message: "sessionId is required"}
	}
	runtime, err := open(ctx, sessionID)
	if err != nil {
		return nil, applicationError(err)
	}
	defer runtime.Close(context.Background())
	result, err := action(runtime)
	if err != nil {
		return nil, applicationError(err)
	}
	return result, nil
}

func applicationError(err error) *rpcError {
	if err == nil {
		return nil
	}
	code := "runtime_error"
	switch {
	case errors.Is(err, storage.ErrSubmissionConflict):
		code = "submission_conflict"
	case errors.Is(err, core.ErrSessionBusy):
		code = "session_busy"
	case errors.Is(err, core.ErrTaskPaused):
		code = "task_paused"
	case errors.Is(err, core.ErrTurnNotFound):
		code = "turn_not_found"
	case errors.Is(err, core.ErrSessionInUse):
		code = "session_in_use"
	case errors.Is(err, core.ErrWorkspaceBusy):
		code = "workspace_busy"
	case errors.Is(err, core.ErrWorkspaceIdentityMismatch):
		code = "workspace_identity_mismatch"
	case errors.Is(err, storage.ErrQueuedInputChanged):
		code = "queued_input_changed"
	case errors.Is(err, core.ErrQueuedTurnStarted):
		code = "queued_turn_started"
	case errors.Is(err, plan.ErrPlanUnavailable):
		code = "plan_unavailable"
	case errors.Is(err, analysis.ErrStale), errors.Is(err, storage.ErrSourceChanged):
		code = "source_changed"
	case errors.Is(err, plan.ErrPlanOutdated):
		code = "plan_outdated"
	case errors.Is(err, mcp.ErrServerLifecycleChanged):
		code = "mcp_lifecycle_changed"
	case errors.Is(err, core.ErrModelRetryNotReady):
		code = "model_retry_not_ready"
	case errors.Is(err, core.ErrToolInvocationPersistence):
		code = "tool_invocation_persistence"
	case errors.Is(err, mcp.ErrInteractionUnsupported):
		code = "user_interaction_unsupported"
	case errors.Is(err, mcp.ErrAuthorizationRequired):
		code = "authorization_required"
	case errors.Is(err, mcp.ErrCredentialNotFound):
		code = "credential_not_found"
	}
	return &rpcError{Code: -32000, Message: err.Error(), Data: map[string]string{"code": code}}
}

func (c *connection) readParams(raw json.RawMessage, value any) *rpcError {
	if err := decodeParams(raw, value); err != nil {
		return err
	}
	return nil
}

var _ http.Handler = (*Server)(nil)
