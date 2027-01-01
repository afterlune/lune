package client

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/afterlune/lune/desktop/internal/platform"
	"github.com/coder/websocket"
)

// ErrRemoteAuthorization requires a new user decision; reconnecting with
// the rejected credential cannot repair it.
var ErrRemoteAuthorization = errors.New("Remote authorization rejected · update the access token")

type socket struct{ conn *websocket.Conn }

func (s socket) read() ([]byte, error) {
	kind, b, err := s.conn.Read(context.Background())
	if err != nil || kind != websocket.MessageText {
		return nil, io.EOF
	}
	return b, nil
}
func (s socket) write(b []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return s.conn.Write(ctx, websocket.MessageText, b)
}
func (s socket) close() { go s.conn.CloseNow() }

func DialRemote(ctx context.Context, endpoint, token, version string) (*Client, error) {
	return dialRemote(ctx, http.DefaultTransport, endpoint, token, version)
}

func dialRemote(ctx context.Context, transport http.RoundTripper, endpoint, token, version string) (*Client, error) {
	addr, err := platform.Address(endpoint)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(token) == "" || strings.ContainsAny(token, "\r\n") {
		return nil, errors.New("a remote access token is required")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	// A redirect could forward an Authorization header to a different endpoint.
	h := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	conn, response, err := websocket.Dial(ctx, addr, &websocket.DialOptions{
		HTTPClient: h, HTTPHeader: http.Header{"Authorization": {"Bearer " + token}},
	})
	if err != nil {
		if response != nil && (response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden) {
			return nil, ErrRemoteAuthorization
		}
		return nil, errors.New("remote connection failed · check address, TLS and authorization")
	}
	conn.SetReadLimit(MaxFrame)
	c, err := connect(ctx, socket{conn}, version)
	if err != nil {
		return nil, err
	}
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-c.Done():
				return
			case <-ticker.C:
				ping, stop := context.WithTimeout(context.Background(), 10*time.Second)
				err := conn.Ping(ping)
				stop()
				if err != nil {
					c.Close()
					return
				}
			}
		}
	}()
	return c, nil
}
