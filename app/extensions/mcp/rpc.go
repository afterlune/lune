package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const protocolVersion = "2025-11-25"

const requestTimeout = 5 * time.Minute

type rpcRequest struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      uint64         `json:"id"`
	Method  string         `json:"method"`
	Params  map[string]any `json:"params"`
}

type rpcNotification struct {
	JSONRPC string         `json:"jsonrpc"`
	Method  string         `json:"method"`
	Params  map[string]any `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method,omitempty"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type transport interface {
	Request(context.Context, string, map[string]any, string, []headerBinding) (json.RawMessage, error)
	Notify(context.Context, string, map[string]any) error
	SetProtocolVersion(string)
	SetNotificationHandler(func(string))
	Close() error
}

type clientInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

func requestParams(params map[string]any) map[string]any {
	if params == nil {
		return map[string]any{}
	}
	return params
}

// Only explicit rejection or proof that dispatch never began makes a
// transport failure safe to treat as a normal tool error.
type rejectedRequest struct{ error }

func (e rejectedRequest) Unwrap() error { return e.error }

func responseResult(response rpcResponse) (json.RawMessage, error) {
	if response.Error != nil {
		return nil, rejectedRequest{fmt.Errorf("MCP request failed (%d): %s", response.Error.Code, response.Error.Message)}
	}
	if len(response.Result) == 0 || !json.Valid(response.Result) {
		return nil, errors.New("MCP server returned an invalid response")
	}
	return append(json.RawMessage(nil), response.Result...), nil
}

var ErrAuthorizationRequired = errors.New("MCP server requires authorization")

type httpTransport struct {
	endpoint          string
	serverName        string
	clientMetadataURL string
	client            *http.Client
	browser           BrowserOpener
	credentials       CredentialStorage
	sequence          atomic.Uint64
	oauthMu           sync.Mutex
	oauth             *oauthRecord
	oauthLoaded       bool
	sessionMu         sync.RWMutex
	sessionID         string
	protocolVersion   string
	notifyMu          sync.RWMutex
	onNotification    func(string)
}

func newHTTPTransport(serverName string, config ServerConfig, browser BrowserOpener, credentials CredentialStorage) *httpTransport {
	if browser == nil {
		browser = SystemBrowserOpener{}
	}
	if credentials == nil {
		credentials = KeyringStorage{}
	}
	return &httpTransport{
		endpoint: config.URL, serverName: serverName, clientMetadataURL: config.ClientMetadataURL,
		browser: browser, credentials: credentials, protocolVersion: protocolVersion,
		client: &http.Client{Timeout: requestTimeout, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }},
	}
}

func (client *httpTransport) SetProtocolVersion(version string) {
	if strings.TrimSpace(version) == "" {
		return
	}
	client.sessionMu.Lock()
	client.protocolVersion = version
	client.sessionMu.Unlock()
}

func (client *httpTransport) currentProtocolVersion() string {
	client.sessionMu.RLock()
	version := client.protocolVersion
	client.sessionMu.RUnlock()
	if version == "" {
		return protocolVersion
	}
	return version
}

func (client *httpTransport) currentSessionID() string {
	client.sessionMu.RLock()
	id := client.sessionID
	client.sessionMu.RUnlock()
	return id
}

func (client *httpTransport) captureSessionID(response *http.Response) {
	if response == nil {
		return
	}
	if id := strings.TrimSpace(response.Header.Get("Mcp-Session-Id")); id != "" {
		client.sessionMu.Lock()
		client.sessionID = id
		client.sessionMu.Unlock()
	}
}

func (client *httpTransport) SetNotificationHandler(handler func(string)) {
	client.notifyMu.Lock()
	client.onNotification = handler
	client.notifyMu.Unlock()
}

func (client *httpTransport) emitNotification(method string) {
	client.notifyMu.RLock()
	handler := client.onNotification
	client.notifyMu.RUnlock()
	if handler != nil && method != "" {
		handler(method)
	}
}

func (client *httpTransport) Request(ctx context.Context, method string, params map[string]any, name string, bindings []headerBinding) (json.RawMessage, error) {
	id := client.sequence.Add(1)
	body, err := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: requestParams(params)})
	if err != nil {
		return nil, rejectedRequest{err}
	}
	response, err := client.doAuthenticatedPost(ctx, body, method, name, bindings, params)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	contentType := strings.ToLower(response.Header.Get("Content-Type"))
	switch {
	case strings.Contains(contentType, "application/json"):
		var rpc rpcResponse
		if err := json.NewDecoder(io.LimitReader(response.Body, 32<<20)).Decode(&rpc); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				err = errors.Join(errHTTPUnavailable, err)
			}
			return nil, fmt.Errorf("decode MCP HTTP response: %w", err)
		}
		if !rpcIDMatches(rpc.ID, id) {
			return nil, errors.New("MCP HTTP server returned a mismatched JSON-RPC ID")
		}
		return responseResult(rpc)
	case strings.Contains(contentType, "text/event-stream"):
		return readSSE(io.LimitReader(response.Body, 32<<20), id, client.emitNotification)
	default:
		return nil, fmt.Errorf("MCP HTTP server returned unsupported content type %q", contentType)
	}
}

func (client *httpTransport) Notify(ctx context.Context, method string, params map[string]any) error {
	body, err := json.Marshal(rpcNotification{JSONRPC: "2.0", Method: method, Params: params})
	if err != nil {
		return err
	}
	response, err := client.doAuthenticatedPost(ctx, body, method, "", nil, nil)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	contentType := strings.ToLower(response.Header.Get("Content-Type"))
	if strings.Contains(contentType, "text/event-stream") {
		_, _ = readSSE(io.LimitReader(response.Body, 32<<20), 0, client.emitNotification)
		return nil
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64*1024))
	return nil
}

func (client *httpTransport) currentOAuthToken() *oauthRecord {
	client.oauthMu.Lock()
	defer client.oauthMu.Unlock()
	if !client.oauthLoaded || client.oauth == nil {
		return nil
	}
	copy := *client.oauth
	return &copy
}

func (client *httpTransport) doAuthenticatedPost(ctx context.Context, body []byte, method, name string, bindings []headerBinding, params map[string]any) (*http.Response, error) {
	token := client.currentOAuthToken()
	response, err := client.post(ctx, body, method, name, bindings, params, token)
	if err != nil {
		return nil, fmt.Errorf("MCP HTTP request failed: %w", err)
	}
	if response.StatusCode == http.StatusUnauthorized {
		_ = response.Body.Close()
		if token == nil {
			token, err = client.loadOAuthRecord()
			if err != nil {
				return nil, rejectedRequest{fmt.Errorf("load MCP OAuth credentials from the system keyring: %w", err)}
			}
		}
		if token == nil {
			return nil, rejectedRequest{fmt.Errorf("%w: server %q requires authorization", ErrAuthorizationRequired, client.serverName)}
		}
		if token.ExpiresAt > 0 && time.Now().Unix() >= token.ExpiresAt {
			token, err = client.refresh(ctx, token)
			if err != nil {
				return nil, rejectedRequest{fmt.Errorf("refresh MCP OAuth credentials: %w", err)}
			}
		}
		response, err = client.post(ctx, body, method, name, bindings, params, token)
		if err != nil {
			return nil, fmt.Errorf("retry authorized MCP request: %w", err)
		}
		if response.StatusCode == http.StatusUnauthorized && token.RefreshToken != "" {
			_ = response.Body.Close()
			token, err = client.refresh(ctx, token)
			if err != nil {
				return nil, rejectedRequest{fmt.Errorf("refresh MCP OAuth credentials: %w", err)}
			}
			response, err = client.post(ctx, body, method, name, bindings, params, token)
			if err != nil {
				return nil, fmt.Errorf("retry refreshed MCP request: %w", err)
			}
		}
	}
	switch response.StatusCode {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		_ = response.Body.Close()
		return nil, fmt.Errorf("%w: status %d", errHTTPUnavailable, response.StatusCode)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		_ = response.Body.Close()
		if response.StatusCode == http.StatusForbidden && strings.Contains(strings.ToLower(response.Header.Get("WWW-Authenticate")), "insufficient_scope") {
			return nil, rejectedRequest{fmt.Errorf("MCP server requires additional OAuth scopes; run /mcp auth %s", client.serverName)}
		}
		err := fmt.Errorf("MCP HTTP server returned status %d", response.StatusCode)
		if response.StatusCode >= 400 && response.StatusCode < 500 && response.StatusCode != http.StatusRequestTimeout {
			return nil, rejectedRequest{err}
		}
		return nil, err
	}
	client.captureSessionID(response)
	return response, nil
}

func (client *httpTransport) post(ctx context.Context, body []byte, method, name string, bindings []headerBinding, params map[string]any, token *oauthRecord) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, client.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, rejectedRequest{err}
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("MCP-Protocol-Version", client.currentProtocolVersion())
	if sessionID := client.currentSessionID(); sessionID != "" {
		request.Header.Set("Mcp-Session-Id", sessionID)
	}
	request.Header.Set("Mcp-Method", method)
	if name != "" {
		request.Header.Set("Mcp-Name", encodeHeaderValue(name))
	}
	if token != nil && token.AccessToken != "" {
		request.Header.Set("Authorization", "Bearer "+token.AccessToken)
	}
	if method == "tools/call" {
		var args map[string]any
		_ = json.Unmarshal(mustJSON(params["arguments"]), &args)
		for _, binding := range bindings {
			value, ok := argumentAt(args, binding.path)
			if !ok || value == nil {
				continue
			}
			encoded, ok := encodeHeaderParameter(value, binding.valueType)
			if !ok {
				return nil, rejectedRequest{fmt.Errorf("MCP tool argument at %s cannot be encoded as an HTTP header", strings.Join(binding.path, "."))}
			}
			request.Header.Set("Mcp-Param-"+textproto.CanonicalMIMEHeaderKey(binding.headerName), encoded)
		}
	}
	var connected atomic.Bool
	_, standard := client.client.Transport.(*http.Transport)
	if method == "tools/call" && (client.client.Transport == nil || standard) {
		request = request.WithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
			GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
		}))
	} else {
		connected.Store(true)
	}
	response, err := client.client.Do(request)
	if err != nil {
		err = errors.Join(errHTTPUnavailable, err)
		if !connected.Load() {
			return nil, rejectedRequest{err}
		}
		return nil, err
	}
	return response, nil
}

func readSSE(reader io.Reader, requestID uint64, onNotification func(string)) (json.RawMessage, error) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 32<<20)
	var data strings.Builder
	var final json.RawMessage
	handleEvent := func(payload string) (json.RawMessage, bool, error) {
		var message rpcResponse
		if json.Unmarshal([]byte(payload), &message) != nil {
			return nil, false, nil
		}
		if len(message.ID) == 0 {
			if message.Method != "" && onNotification != nil {
				onNotification(message.Method)
			}
			return nil, false, nil
		}
		if requestID == 0 || !rpcIDMatches(message.ID, requestID) {
			return nil, true, nil
		}
		result, err := responseResult(message)
		if err != nil {
			return nil, false, err
		}
		return result, false, nil
	}
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if data.Len() > 0 {
				result, _, err := handleEvent(data.String())
				if err != nil {
					return nil, err
				}
				if result != nil {
					final = result
				}
				data.Reset()
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read MCP SSE response: %w", err)
	}
	if data.Len() > 0 {
		result, mismatched, err := handleEvent(data.String())
		if err != nil {
			return nil, err
		}
		if mismatched && len(final) == 0 && requestID > 0 {
			return nil, errors.New("MCP SSE server returned a mismatched JSON-RPC ID")
		}
		if result != nil {
			return result, nil
		}
	}
	if requestID == 0 {
		return nil, nil
	}
	if len(final) == 0 {
		return nil, fmt.Errorf("%w: SSE stream ended without a final response", errHTTPUnavailable)
	}
	return final, nil
}

func rpcIDMatches(raw json.RawMessage, expected uint64) bool {
	var id uint64
	return json.Unmarshal(raw, &id) == nil && id == expected
}

func mustJSON(value any) []byte {
	data, _ := json.Marshal(value)
	return data
}

func encodeHeaderValue(value string) string {
	plain := true
	for _, char := range []byte(value) {
		if char != '\t' && (char < 0x20 || char > 0x7e) {
			plain = false
			break
		}
	}
	if strings.TrimSpace(value) != value || strings.HasPrefix(value, "=?base64?") && strings.HasSuffix(value, "?=") {
		plain = false
	}
	if plain {
		return value
	}
	return "=?base64?" + base64.StdEncoding.EncodeToString([]byte(value)) + "?="
}

func (client *httpTransport) Close() error {
	if client == nil {
		return nil
	}
	client.sessionMu.Lock()
	sessionID := client.sessionID
	version := client.protocolVersion
	client.sessionID = ""
	client.sessionMu.Unlock()
	if sessionID == "" {
		return nil
	}
	if version == "" {
		version = protocolVersion
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodDelete, client.endpoint, nil)
	if err != nil {
		return nil
	}
	request.Header.Set("Mcp-Session-Id", sessionID)
	request.Header.Set("MCP-Protocol-Version", version)
	if token := client.currentOAuthToken(); token != nil && token.AccessToken != "" {
		request.Header.Set("Authorization", "Bearer "+token.AccessToken)
	}
	response, err := client.client.Do(request)
	if err == nil && response != nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
		_ = response.Body.Close()
	}
	return nil
}
