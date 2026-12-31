package modelauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/afterlune/lune/app/adapters/model/responses"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/model/cachewire"
	"github.com/coder/websocket"
)

const (
	chatGPTSocketLimit   = 8
	chatGPTSocketIdle    = 15 * time.Minute
	chatGPTSocketBackoff = time.Minute
	chatGPTMaxEventSize  = 8 * 1024 * 1024
)

type chatGPTSocketKey struct {
	endpoint string
	thread   string
	auth     [sha256.Size]byte
}

type chatGPTSocket struct {
	conn           *websocket.Conn
	stopReader     context.CancelFunc
	events         <-chan []byte
	closed         <-chan struct{}
	request        [sha256.Size]byte
	history        [][sha256.Size]byte
	responseID     string
	busy           bool
	timer          *time.Timer
	idleSince      time.Time
	ready          chan struct{} // protected by pool.mu, non-nil only during speculative dial
	handshakeState string
}

func (s *chatGPTSocket) fullReason(settings [sha256.Size]byte, input [][sha256.Size]byte) string {
	switch {
	case s.responseID == "":
		return "no_previous_response"
	case settings != s.request:
		return "settings_changed"
	case len(input) < len(s.history):
		return "history_shortened"
	case !slices.Equal(s.history, input[:len(s.history)]):
		return "history_changed"
	case len(input) == len(s.history):
		return "empty_suffix"
	default:
		return ""
	}
}

type chatGPTSocketPool struct {
	mu          sync.Mutex
	sockets     map[chatGPTSocketKey]*chatGPTSocket
	backoffTill time.Time
}

func isChatGPTSSEOnly(request *http.Request) bool {
	return request.Header.Get("thread-id") == "" || os.Getenv("LUNE_CHATGPT_TRANSPORT") == "sse"
}

func socketKey(r *http.Request) chatGPTSocketKey {
	return chatGPTSocketKey{endpoint: r.URL.String(), thread: r.Header.Get("thread-id"), auth: sha256.Sum256([]byte(r.Header.Get("Authorization")))}
}

// Only a real request can evict an idle thread. A speculative dial never
// displaces an admitted request or a usable continuation.
func (p *chatGPTSocketPool) acquire(ctx context.Context, key chatGPTSocketKey, preconnect bool) (*chatGPTSocket, string) {
	var retired *chatGPTSocket
	p.mu.Lock()
	defer func() {
		p.mu.Unlock()
		if retired != nil {
			retired.close()
		}
	}()
	if s := p.sockets[key]; s != nil && s.ready != nil && !preconnect {
		ready := s.ready
		p.mu.Unlock()
		select {
		case <-ready:
		case <-ctx.Done():
		}
		p.mu.Lock()
	}
	if ctx.Err() != nil {
		return nil, "canceled"
	}
	reason := ""
	if s := p.sockets[key]; s != nil {
		if s.busy {
			return nil, "socket_busy"
		}
		if preconnect {
			return nil, "already_open"
		}
		s.timer.Stop()
		s.timer = nil
		s.busy = true
		select {
		case <-s.closed:
			delete(p.sockets, key)
			retired = s
			reason = "socket_closed"
		default:
			return s, ""
		}
	}
	if time.Now().Before(p.backoffTill) {
		return nil, "dial_backoff"
	}
	if len(p.sockets) >= chatGPTSocketLimit {
		var oldest *chatGPTSocket
		var victim chatGPTSocketKey
		for k, s := range p.sockets {
			if !s.busy && (oldest == nil || s.idleSince.Before(oldest.idleSince)) {
				oldest = s
				victim = k
			}
		}
		if oldest == nil || preconnect {
			return nil, "pool_full"
		}
		oldest.timer.Stop()
		delete(p.sockets, victim)
		retired = oldest
	}
	if p.sockets == nil {
		p.sockets = make(map[chatGPTSocketKey]*chatGPTSocket)
	}
	s := &chatGPTSocket{busy: true}
	if preconnect {
		s.ready = make(chan struct{})
	}
	p.sockets[key] = s
	return s, reason
}

func (p *chatGPTSocketPool) release(key chatGPTSocketKey, socket *chatGPTSocket, reusable bool) {
	p.mu.Lock()
	if socket.ready != nil {
		close(socket.ready)
		socket.ready = nil
	}
	if reusable {
		socket.idleSince = time.Now()
		socket.busy = false
		var timer *time.Timer
		timer = time.AfterFunc(chatGPTSocketIdle, func() {
			p.mu.Lock()
			if socket.timer != timer || socket.busy || p.sockets[key] != socket {
				p.mu.Unlock()
				return
			}
			delete(p.sockets, key)
			p.mu.Unlock()
			socket.close()
		})
		socket.timer = timer
		p.mu.Unlock()
		return
	}
	delete(p.sockets, key)
	p.mu.Unlock()
	socket.close()
}

func (s *chatGPTSocket) close() {
	if s.conn == nil {
		return
	}
	s.stopReader()
	_ = s.conn.CloseNow()
}

func (s *chatGPTSocket) startReader() {
	ctx, cancel := context.WithCancel(context.Background())
	events := make(chan []byte, 1)
	closed := make(chan struct{})
	conn := s.conn
	s.stopReader, s.events, s.closed = cancel, events, closed
	go func() {
		defer close(events)
		defer close(closed)
		for {
			kind, data, err := conn.Read(ctx)
			if err != nil || kind != websocket.MessageText {
				return
			}
			select {
			case events <- data:
			case <-ctx.Done():
				return
			}
		}
	}()
}

func (s *chatGPTSocket) read(ctx context.Context) ([]byte, error) {
	select {
	case data, ok := <-s.events:
		if !ok {
			return nil, ambiguousChatGPTSocketError(ctx)
		}
		return data, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// A nil response and error mean the caller can safely send the full SSE request.
func (p *chatGPTSocketPool) roundTrip(request *http.Request, body map[string]json.RawMessage) (*http.Response, error) {
	ctx := request.Context()
	key := socketKey(request)
	socket, why := p.acquire(ctx, key, false)
	if socket == nil {
		cachewire.ObserveConnection(ctx, why, false)
		return nil, ctx.Err()
	}
	reserved := true
	defer func() {
		if reserved {
			p.release(key, socket, false)
		}
	}()
	select {
	case <-socket.closed:
		cachewire.ObserveConnection(ctx, "socket_closed", false)
		return nil, nil
	default:
	}
	if raw := body["input"]; len(raw) == 0 || raw[0] != '[' {
		cachewire.ObserveConnection(ctx, "non_item_input", false)
		return nil, nil
	}
	create := maps.Clone(body)
	delete(create, "stream")
	create["type"] = json.RawMessage(`"response.create"`)
	settings, items, fingerprints, err := chatGPTSocketRequest(create)
	if err != nil {
		return nil, err
	}
	reason := socket.fullReason(settings, fingerprints)
	if why != "" {
		reason = why
	}
	continued := reason == ""
	preconnected := socket.conn != nil && socket.responseID == ""
	cachewire.ObserveConnection(ctx, reason, preconnected)
	if continued {
		create["previous_response_id"], _ = json.Marshal(socket.responseID)
		create["input"], err = json.Marshal(items[len(socket.history):])
		if err != nil {
			return nil, err
		}
		items = items[len(socket.history):]
	}
	data, err := json.Marshal(create)
	if err != nil {
		return nil, err
	}
	responses.ObservePromptCachePayload(request, len(create["input"]), len(create["tools"]), len(create["instructions"]))
	responseHeaders := http.Header{"Content-Type": {"text/event-stream"}}
	if turnState := request.Header.Get("x-codex-turn-state"); turnState != "" {
		responseHeaders.Set("x-codex-turn-state", turnState)
	}
	if socket.conn == nil && !p.dial(request, socket, false) {
		cachewire.ObserveConnection(ctx, "dial_failed", false)
		return nil, ctx.Err()
	}
	if socket.handshakeState != "" {
		responseHeaders.Set("x-codex-turn-state", socket.handshakeState)
		socket.handshakeState = ""
	}
	if err := socket.conn.Write(ctx, websocket.MessageText, data); err != nil {
		return nil, ambiguousChatGPTSocketError(ctx)
	}
	first, event, err := socket.readEvent(ctx, responseHeaders)
	if err != nil {
		return nil, err
	}
	if reason := event.replayReason(continued); reason != "" {
		cachewire.ObserveConnection(ctx, reason, preconnected)
		responses.ObservePromptCacheTransport(request, "websocket", false, len(items), len(data))
		return nil, nil
	}
	responses.ObservePromptCacheRequest(request, body)
	responses.ObservePromptCacheTransport(request, "websocket", continued, len(items), len(data))
	if event.Type == "error" && event.Status >= 400 && event.Status <= 599 {
		responseHeaders.Set("Content-Type", "application/json")
		return &http.Response{
			StatusCode: event.Status, Request: request, Header: responseHeaders,
			Body: io.NopCloser(bytes.NewReader(first)),
		}, nil
	}
	stream := &chatGPTSocketStream{
		ctx: ctx, socket: socket, first: first, firstEvent: event, headers: responseHeaders,
		settings: settings, input: fingerprints,
		release: func(reusable bool) { p.release(key, socket, reusable) },
	}
	reserved = false
	return &http.Response{
		StatusCode: http.StatusOK, Request: request, Body: stream,
		Header: responseHeaders,
	}, nil
}

func chatGPTSocketRequest(body map[string]json.RawMessage) ([sha256.Size]byte, []json.RawMessage, [][sha256.Size]byte, error) {
	static := maps.Clone(body)
	delete(static, "input")
	wire, err := json.Marshal(static)
	if err != nil {
		return [sha256.Size]byte{}, nil, nil, err
	}
	var input []json.RawMessage
	if raw := body["input"]; len(raw) > 0 && raw[0] == '[' {
		if err := json.Unmarshal(raw, &input); err != nil {
			return [sha256.Size]byte{}, nil, nil, err
		}
	}
	fingerprints, err := chatGPTItemFingerprints(input)
	return sha256.Sum256(wire), input, fingerprints, err
}

func chatGPTItemFingerprints(items []json.RawMessage) ([][sha256.Size]byte, error) {
	hashes := make([][sha256.Size]byte, 0, len(items))
	for _, item := range items {
		decoder := json.NewDecoder(bytes.NewReader(item))
		decoder.UseNumber()
		var value any
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		canonical, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		hashes = append(hashes, sha256.Sum256(canonical))
	}
	return hashes, nil
}

type chatGPTSocketEvent struct {
	Type     string
	Code     string
	Status   int
	Error    *model.ResponseError
	Response json.RawMessage
	Headers  map[string]json.RawMessage
}

func (s *chatGPTSocket) readEvent(ctx context.Context, headers http.Header) ([]byte, chatGPTSocketEvent, error) {
	for {
		raw, err := s.read(ctx)
		if err != nil {
			return nil, chatGPTSocketEvent{}, err
		}
		var event chatGPTSocketEvent
		if err := json.Unmarshal(raw, &event); err != nil || event.Type == "" {
			return nil, chatGPTSocketEvent{}, ambiguousChatGPTSocketError(ctx)
		}
		switch event.Type {
		case "response.metadata", "codex.response.metadata":
			for key, raw := range event.Headers {
				var value string
				if strings.EqualFold(key, "x-codex-turn-state") && json.Unmarshal(raw, &value) == nil &&
					value != "" && !strings.ContainsAny(value, "\r\n") && headers.Get(key) == "" {
					headers.Set(key, value)
				}
			}
		case "codex.rate_limits":
			// A quota notice can arrive before a response is accepted.
		default:
			return raw, event, nil
		}
	}
}

func (e chatGPTSocketEvent) replayReason(continued bool) string {
	if e.Type != "error" {
		return ""
	}
	code := e.Code
	if e.Error != nil && e.Error.Code != "" {
		code = e.Error.Code
	}
	if code == "websocket_connection_limit_reached" || (continued && code == "previous_response_not_found") {
		return code
	}
	return ""
}

// The generation may have been accepted. Do not repeat it over SSE.
func ambiguousChatGPTSocketError(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return &model.RequestError{
		Category: model.ErrorUnknown,
		Code:     "chatgpt_websocket_ambiguous", Ambiguous: true,
		Cause: errors.New("ChatGPT WebSocket closed before the outcome of the request was known"),
	}
}

// Bridge WebSocket JSON events into the same decoder and error classifier as SSE.
type chatGPTSocketStream struct {
	ctx        context.Context
	socket     *chatGPTSocket
	first      []byte
	firstEvent chatGPTSocketEvent
	headers    http.Header
	pending    []byte
	settings   [sha256.Size]byte
	input      [][sha256.Size]byte
	release    func(bool)
	done       bool
	reusable   bool
}

func (s *chatGPTSocketStream) Read(dst []byte) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	if len(s.pending) == 0 {
		if s.done {
			return 0, io.EOF
		}
		raw, event := s.first, s.firstEvent
		s.first = nil
		s.firstEvent = chatGPTSocketEvent{}
		if raw == nil {
			var err error
			raw, event, err = s.socket.readEvent(s.ctx, s.headers)
			if err != nil {
				return 0, err
			}
		}
		switch event.Type {
		case "response.completed":
			s.done = true
			s.rememberResponse(event.Response)
		case "response.failed", "response.incomplete", "error":
			s.done = true
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, raw); err != nil {
			return 0, ambiguousChatGPTSocketError(s.ctx)
		}
		s.pending = append([]byte("data: "), compact.Bytes()...)
		s.pending = append(s.pending, '\n', '\n')
	}
	n := copy(dst, s.pending)
	s.pending = s.pending[n:]
	return n, nil
}

func (s *chatGPTSocketStream) rememberResponse(raw json.RawMessage) {
	var response model.ModelResponse
	if json.Unmarshal(raw, &response) != nil || response.Status != "completed" || !response.Complete() || response.ID == "" {
		return
	}
	output, err := responses.ResponseReplayInput(&response)
	if err != nil {
		return
	}
	wire, err := json.Marshal(output)
	if err != nil {
		return
	}
	var items []json.RawMessage
	if json.Unmarshal(wire, &items) != nil {
		return
	}
	hashes, err := chatGPTItemFingerprints(items)
	if err != nil {
		return
	}
	s.socket.responseID = response.ID
	s.socket.request = s.settings
	s.socket.history = append(s.input, hashes...)
	s.reusable = true
}

func (s *chatGPTSocketStream) Close() error {
	if s.release != nil {
		s.release(s.reusable)
		s.release = nil
	}
	return nil
}

func (p *chatGPTSocketPool) dial(request *http.Request, socket *chatGPTSocket, speculative bool) bool {
	ctx := request.Context()

	endpoint := *request.URL
	switch endpoint.Scheme {
	case "https":
		endpoint.Scheme = "wss"
	case "http":
		endpoint.Scheme = "ws"
	default:
		return false
	}
	headers := request.Header.Clone()
	headers.Del("Content-Type")
	headers.Del("Accept")
	dialCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	conn, upgraded, dialErr := websocket.Dial(dialCtx, endpoint.String(), &websocket.DialOptions{
		HTTPHeader: headers, HTTPClient: &http.Client{CheckRedirect: rejectRedirect},
	})
	cancel()
	if dialErr != nil {
		if speculative || ctx.Err() != nil {
			return false
		}
		p.mu.Lock()
		p.backoffTill = time.Now().Add(chatGPTSocketBackoff)
		p.mu.Unlock()
		return false
	}
	conn.SetReadLimit(chatGPTMaxEventSize)
	socket.conn = conn
	if turnState := upgraded.Header.Get("x-codex-turn-state"); turnState != "" {
		socket.handshakeState = turnState
	}
	socket.startReader()

	return true
}
