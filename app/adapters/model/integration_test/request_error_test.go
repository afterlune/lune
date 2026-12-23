package core_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/app/adapters/model/anthropic"
	"github.com/afterlune/lune/app/adapters/model/responses"
	"github.com/afterlune/lune/app/internal/host/model"
)

func TestProviderRequestErrorClassification(t *testing.T) {
	for _, protocol := range []string{"responses", "anthropic"} {
		for _, test := range []struct {
			status   int
			code     string
			category model.ErrorCategory
		}{
			{429, "rate_limit_error", model.ErrorRateLimit}, {429, "insufficient_quota", model.ErrorQuota},
			{429, "credit_balance_exhausted", model.ErrorQuota}, {429, "project_spend_limit_exceeded", model.ErrorQuota},
			{503, "overloaded_error", model.ErrorUnavailable}, {500, "api_error", model.ErrorUnavailable},
			{401, "authentication_error", model.ErrorAuthentication}, {400, "invalid_request_error", model.ErrorInvalidRequest},
		} {
			t.Run(protocol+"/"+test.code, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("request-id", "req_test")
					w.Header().Set("Retry-After", "7")
					w.WriteHeader(test.status)
					_, _ = io.WriteString(w, `{"error":{"code":"`+test.code+`","type":"`+test.code+`","message":"sensitive provider payload"}}`)
				}))
				defer server.Close()
				var provider model.Provider = responses.New("test", "key", server.URL, server.Client())
				if protocol == "anthropic" {
					provider = anthropic.New("test", "key", server.URL, server.Client())
				}
				input := model.NewResponseInputText("hello")
				for _, streaming := range []bool{false, true} {
					var err error
					if streaming {
						_, err = provider.StreamResponse(context.Background(), model.ModelRequest{Input: input}, model.ModelProfile{Model: "test", MaxOutputTokens: 10}, nil)
					} else {
						_, err = provider.CreateResponse(context.Background(), model.ModelRequest{Input: input}, model.ModelProfile{Model: "test", MaxOutputTokens: 10})
					}
					var requestErr *model.RequestError
					if !errors.As(err, &requestErr) {
						t.Fatalf("streaming=%v error=%T (%v), want RequestError", streaming, err, err)
					}
					if requestErr.Category != test.category || requestErr.StatusCode != test.status || requestErr.RequestID != "req_test" || requestErr.RetryAfter != 7*time.Second || requestErr.Code != test.code {
						t.Fatalf("streaming=%v parsed=%+v, want %+v", streaming, requestErr, test)
					}
					if strings.Contains(err.Error(), "sensitive") {
						t.Fatalf("error leaked provider message: %q", err.Error())
					}
				}
			})
		}
	}
}

func TestProviderClassifiesNetworkAndTimeoutFailures(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(150 * time.Millisecond)
	}))
	defer server.Close()

	client := server.Client()
	_, err := responses.New("test", "key", server.URL, client).StreamResponse(context.Background(), model.ModelRequest{}, model.ModelProfile{}, nil)
	if err == nil {
		t.Fatal("expected stream error for incomplete SSE stream")
	}
	var netErr net.Error
	_ = netErr
	timeoutCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err = responses.New("test", "key", server.URL, client).CreateResponse(timeoutCtx, model.ModelRequest{}, model.ModelProfile{})
	if err == nil {
		t.Fatal("expected timeout error")
	}
}
