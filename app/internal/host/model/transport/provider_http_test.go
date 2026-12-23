package modeltransport

import (
	"bufio"
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"net/url"
	"testing"

	publicmodel "github.com/afterlune/lune/app/internal/host/model"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

type errorReader struct {
	err error
}

func (r errorReader) Read([]byte) (int, error) { return 0, r.err }

type zeroReader struct{}

func (zeroReader) Read(buffer []byte) (int, error) {
	clear(buffer)
	return len(buffer), nil
}

func TestPostJSONClassifiesHTTP2ConnectionLossAsRetryableNetwork(t *testing.T) {
	cause := errors.New("http2: client connection lost")
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, &url.Error{Op: "Post", URL: "https://api.example.test/responses", Err: cause}
	})}
	_, err := PostJSON(context.Background(), client, "https://api.example.test/responses", nil, map[string]string{"model": "test"})
	var requestErr *publicmodel.RequestError
	if !errors.As(err, &requestErr) || requestErr.Category != publicmodel.ErrorNetwork || !requestErr.Retryable() || !errors.Is(err, cause) {
		t.Fatalf("error = %#v", err)
	}
}

func TestTransportErrorKeepsFailureOriginsSeparate(t *testing.T) {
	for _, test := range []struct {
		name      string
		err       error
		category  publicmodel.ErrorCategory
		retryable bool
	}{
		{name: "connection reset", err: errors.New("connection reset by peer"), category: publicmodel.ErrorNetwork, retryable: true},
		{name: "unexpected EOF", err: io.ErrUnexpectedEOF, category: publicmodel.ErrorNetwork, retryable: true},
		{name: "deadline", err: context.DeadlineExceeded, category: publicmodel.ErrorTimeout, retryable: true},
		{name: "untrusted certificate", err: &url.Error{Op: "Post", URL: "https://example.test", Err: x509.UnknownAuthorityError{}}, category: publicmodel.ErrorInvalidRequest},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := TransportError(test.err)
			var requestErr *publicmodel.RequestError
			if !errors.As(err, &requestErr) || requestErr.Category != test.category || requestErr.Retryable() != test.retryable || !errors.Is(err, test.err) {
				t.Fatalf("TransportError(%v) = %#v", test.err, err)
			}
		})
	}

	if err := TransportError(context.Canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled error = %v", err)
	}
}

func TestPostJSONRejectsUnsupportedEndpointAsInvalidRequest(t *testing.T) {
	_, err := PostJSON(context.Background(), http.DefaultClient, "ftp://example.test/responses", nil, map[string]string{"model": "test"})
	var requestErr *publicmodel.RequestError
	if !errors.As(err, &requestErr) || requestErr.Category != publicmodel.ErrorInvalidRequest || requestErr.Retryable() || requestErr.Code != "unsupported_endpoint_scheme" {
		t.Fatalf("error = %#v", err)
	}
}

func TestWireDecodingRejectsMalformedDataAsProtocol(t *testing.T) {
	var decoded map[string]any
	if err := DecodeSSEJSON(`{"broken":`, &decoded); !isProtocolFailure(err, "invalid_json") {
		t.Fatalf("malformed JSON error = %#v", err)
	}
	if err := DecodeSSEJSON("[DONE]", &decoded); !isProtocolFailure(err, "unexpected_done") {
		t.Fatalf("unexpected done error = %#v", err)
	}
	err := ScanSSE(context.Background(), errorReader{err: bufio.ErrTooLong}, func(string, string) error { return nil })
	if !isProtocolFailure(err, "sse_event_too_large") {
		t.Fatalf("oversized event error = %#v", err)
	}
	_, err = ResponseBody(&http.Response{Body: io.NopCloser(zeroReader{})})
	if !isProtocolFailure(err, "response_too_large") {
		t.Fatalf("oversized response error = %#v", err)
	}
}

func isProtocolFailure(err error, code string) bool {
	var requestErr *publicmodel.RequestError
	return errors.As(err, &requestErr) && requestErr.Category == publicmodel.ErrorProtocol && requestErr.Code == code && !requestErr.Retryable()
}
