package modeltransport

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestStreamRequestClientUsesExecutionDeadline(t *testing.T) {
	client := &http.Client{Timeout: 2 * time.Minute}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	streamClient := StreamClient(ctx, client)
	if streamClient == client {
		t.Fatal("stream request should use the longer execution deadline instead of the fallback timeout")
	}
	if streamClient.Timeout != 0 {
		t.Fatalf("stream timeout = %s, want no client timeout when the execution context has a longer deadline", streamClient.Timeout)
	}
	if streamClient.Transport != client.Transport {
		t.Fatal("stream request did not preserve the configured transport")
	}
}

func TestStreamRequestClientKeepsFallbackWithoutLongDeadline(t *testing.T) {
	client := &http.Client{Timeout: 2 * time.Minute}
	if got := StreamClient(context.Background(), client); got != client {
		t.Fatal("stream request without a deadline should retain the fallback client timeout")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if got := StreamClient(ctx, client); got != client {
		t.Fatal("a shorter execution deadline should keep the client fallback timeout")
	}
}

func TestModelHTTPClientHasStageTimeouts(t *testing.T) {
	client := NewHTTPClient()
	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport = %T, want *http.Transport", client.Transport)
	}
	if client.Timeout != requestTimeout || transport.TLSHandshakeTimeout != 25*time.Second || transport.ResponseHeaderTimeout != 90*time.Second || transport.IdleConnTimeout != idleConnTimeout {
		t.Fatalf("client timeouts = total %s, TLS %s, headers %s, idle %s", client.Timeout, transport.TLSHandshakeTimeout, transport.ResponseHeaderTimeout, transport.IdleConnTimeout)
	}
	if transport.DialContext == nil {
		t.Fatal("model transport must set a bounded dialer")
	}
}

func TestModelHTTPClientDoesNotFollowRedirects(t *testing.T) {
	var redirectTargetCalled atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectTargetCalled.Store(true)
		if got := r.Header.Get("Authorization"); got != "Bearer provider-secret" {
			t.Errorf("redirect target Authorization = %q", got)
		}
		if got := r.Header.Get("x-api-key"); got != "provider-secret" {
			t.Errorf("redirect target x-api-key = %q", got)
		}
	}))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer provider-secret" {
			t.Errorf("initial Authorization = %q", got)
		}
		if got := r.Header.Get("x-api-key"); got != "provider-secret" {
			t.Errorf("initial x-api-key = %q", got)
		}
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redirect.Close()

	response, err := PostJSON(context.Background(), NewHTTPClient(), redirect.URL, map[string]string{
		"Authorization": "Bearer provider-secret",
		"x-api-key":     "provider-secret",
	}, map[string]string{"prompt": "test"})
	if err != nil {
		t.Fatalf("PostJSON: %v", err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusFound {
		t.Fatalf("response status = %d, want %d", response.StatusCode, http.StatusFound)
	}
	if redirectTargetCalled.Load() {
		t.Fatal("model HTTP client followed a redirect carrying provider credentials")
	}
	if got := response.Header.Get("Location"); got != target.URL {
		t.Fatalf("redirect location = %q, want %q", got, target.URL)
	}
}
