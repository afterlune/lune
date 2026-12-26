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
	"github.com/coder/websocket"
)

const (
	chatGPTSocketLimit   = 8
	chatGPTSocketIdle    = 2 * time.Minute
	chatGPTSocketBackoff = time.Minute
	chatGPTMaxEventSize  = 8 * 1024 * 1024
)

type chatGPTSocketKey struct {
	endpoint string
	thread   string
	auth     [sha256.Size]byte
}

type chatGPTSocket struct {
	conn       *websocket.Conn
	stopReader context.CancelFunc
	events     <-chan []byte
	closed     <-chan struct{}
	request    [sha256.Size]byte
	history    [][sha256.Size]byte
	responseID string
	busy       bool
	timer      *time.Timer
}

func (s *chatGPTSocket) canContinue(settings [sha256.Size]byte, input [][sha256.Size]byte) bool {
	return s.responseID != "" && settings == s.request && len(input) > len(s.history) &&
		slices.Equal(s.history, input[:len(s.history)])
}

type chatGPTSocketPool struct {
	mu          sync.Mutex
	sockets     map[chatGPTSocketKey]*chatGPTSocket
	backoffTill time.Time
}

func isChatGPTSSEOnly(request *http.Request) bool {
	return request.Header.Get("thread-id") == "" || os.Getenv("LUNE_CHATGPT_TRANSPORT") == "sse"
}

func (p *chatGPTSocketPool) acquire(key chatGPTSocketKey) *chatGPTSocket {
	p.mu.Lock()
	defer p.mu.Unlock()
	if time.Now().Before(p.backoffTill) {
		return nil
	}
	if socket := p.sockets[key]; socket != nil {
		if socket.busy {
			return nil
		}
		socket.timer.Stop()
		socket.timer = nil
		socket.busy = true
		return socket
	}
	if len(p.sockets) >= chatGPTSocketLimit {
		return nil
	}
	if p.sockets == nil {
		p.sockets = make(map[chatGPTSocketKey]*chatGPTSocket)
	}
	socket := &chatGPTSocket{busy: true}
	p.sockets[key] = socket
	return socket
}

func (p *chatGPTSocketPool) release(key chatGPTSocketKey, socket *chatGPTSocket, reusable bool) {
	p.mu.Lock()
	if reusable {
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
	key := chatGPTSocketKey{
		endpoint: request.URL.String(), thread: request.Header.Get("thread-id"),
		auth: sha256.Sum256([]byte(request.Header.Get("Authorization"))),
	}
	socket := p.acquire(key)
	if socket == nil {
		return nil, nil
	}
	reserved := true
	defer func() {
		if reserved {
			p.release(key, socket, false)
		}
	}()
	select {
	case <-socket.closed:
		return nil, nil
	default:
	}
	if raw := body["input"]; len(raw) == 0 || raw[0] != '[' {
		return nil, nil
	}
	create := maps.Clone(body)
	delete(create, "stream")
	create["type"] = json.RawMessage(`"response.create"`)
	settings, items, fingerprints, err := chatGPTSocketRequest(create)
	if err != nil {
		return nil, err
	}
	continued := socket.canContinue(settings, fingerprints)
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
	if socket.conn == nil {
		endpoint := *request.URL
		switch endpoint.Scheme {
		case "https":
			endpoint.Scheme = "wss"
		case "http":
			endpoint.Scheme = "ws"
		default:
			return nil, nil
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
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			p.mu.Lock()
			p.backoffTill = time.Now().Add(chatGPTSocketBackoff)
			p.mu.Unlock()
			return nil, nil
		}
		conn.SetReadLimit(chatGPTMaxEventSize)
		socket.conn = conn
		if turnState := upgraded.Header.Get("x-codex-turn-state"); turnState != "" {
			responseHeaders.Set("x-codex-turn-state", turnState)
		}
		socket.startReader()
	}
	if err := socket.conn.Write(ctx, websocket.MessageText, data); err != nil {
		return nil, ambiguousChatGPTSocketError(ctx)
	}
	first, event, err := socket.readEvent(ctx, responseHeaders)
	if err != nil {
		return nil, err
	}
	responses.ObservePromptCacheTransport(request, "websocket", continued, len(items), len(data))
	if event.canReplay(continued) {
		return nil, nil
	}
	responses.ObservePromptCacheRequest(request, body)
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

func (e chatGPTSocketEvent) canReplay(continued bool) bool {
	if e.Type != "error" {
		return false
	}
	code := e.Code
	if e.Error != nil && e.Error.Code != "" {
		code = e.Error.Code
	}
	return code == "websocket_connection_limit_reached" || (continued && code == "previous_response_not_found")
}

// The generation may have been accepted. Do not repeat it over SSE.
func ambiguousChatGPTSocketError(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return &model.RequestError{
		Category: model.ErrorUnknown,
		Code:     "chatgpt_websocket_ambiguous",
		Cause:    errors.New("ChatGPT WebSocket closed before the outcome of the request was known"),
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
