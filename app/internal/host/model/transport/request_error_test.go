package modeltransport

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	publicmodel "github.com/afterlune/lune/app/internal/host/model"
)

func TestTransportErrorPreservesRequestError(t *testing.T) {
	want := &publicmodel.RequestError{
		Category: publicmodel.ErrorUnknown,
		Code:     "chatgpt_websocket_ambiguous",
		Cause:    errors.New("ambiguous close"),
	}
	got := TransportError(fmt.Errorf("stream failed: %w", want))
	var requestErr *publicmodel.RequestError
	if !errors.As(got, &requestErr) || requestErr != want || requestErr.Retryable() {
		t.Fatalf("TransportError() = %#v, want %#v (non-retryable)", got, want)
	}
}

func TestProviderPayloadErrorKeepsValidatedMissingParameterPath(t *testing.T) {
	err := ProviderPayloadError(400, []byte(`{"error":{"type":"invalid_request_error","code":"missing_required_parameter","message":"Missing required parameter: 'input[0].content[0].annotations'."}}`))
	if err.StatusCode != 400 || err.Code != "missing_required_parameter" || err.Parameter != "input[0].content[0].annotations" {
		t.Fatalf("request error = %#v", err)
	}
	if !strings.Contains(err.Error(), err.Parameter) {
		t.Fatalf("request error does not describe the missing field: %q", err.Error())
	}
}

func TestProviderPayloadErrorDiscardsUnsafeParameter(t *testing.T) {
	err := ProviderPayloadError(400, []byte(`{"error":{"param":"api_key:secret","message":"invalid"}}`))
	if err.Parameter != "" {
		t.Fatalf("unsafe parameter was retained: %q", err.Parameter)
	}
}

func TestProviderPayloadErrorDiscardsUnsafeCode(t *testing.T) {
	err := ProviderPayloadError(400, []byte(`{"error":{"code":"missing_required_parameter\napi_key=secret"}}`))
	if err.Code != "" {
		t.Fatalf("unsafe error code was retained: %q", err.Code)
	}
}
