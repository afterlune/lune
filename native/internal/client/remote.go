package client

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"
)

func Address(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "wss" || u.Hostname() == "" || u.User != nil || u.ForceQuery || u.RawQuery != "" || strings.Contains(raw, "#") {
		return "", errors.New("use a wss:// address without credentials, query or fragment")
	}
	u.Host = strings.ToLower(u.Host)
	if u.Path == "" || u.Path == "/" {
		u.Path = "/v1/runtime"
	}
	return u.String(), nil
}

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
	addr, err := Address(endpoint)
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
	conn, _, err := websocket.Dial(ctx, addr, &websocket.DialOptions{
		HTTPClient: h, HTTPHeader: http.Header{"Authorization": {"Bearer " + token}},
	})
	if err != nil {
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
