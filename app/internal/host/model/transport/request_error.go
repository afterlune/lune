package modeltransport

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	publicmodel "github.com/afterlune/lune/app/internal/host/model"
)

var (
	requestParameterPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(?:(?:\.[A-Za-z_][A-Za-z0-9_]*)|(?:\[[0-9]+\]))*$`)
	missingParameterPattern = regexp.MustCompile(`(?i)missing required parameter:\s*['"]([^'"]+)['"]`)
	requestCodePattern      = regexp.MustCompile(`^[A-Za-z0-9_.:-]+$`)
)

// RequestFailure also handles errors delivered inside a successful HTTP response.
func RequestFailure(status int, code string) *publicmodel.RequestError {
	category := publicmodel.ErrorUnknown
	switch strings.ToLower(code) {
	case "insufficient_quota", "credit_balance_exhausted", "organization_spend_limit_exceeded", "project_spend_limit_exceeded", "organization_usage_limit_exceeded", "billing_error", "quota_exceeded":
		category = publicmodel.ErrorQuota
	case "authentication_error", "invalid_api_key", "permission_error":
		category = publicmodel.ErrorAuthentication
	case "invalid_request_error", "invalid_request", "context_length_exceeded", "context_window_exceeded", "string_above_max_length":
		category = publicmodel.ErrorInvalidRequest
		if isContextWindowCode(code) {
			category = publicmodel.ErrorContextWindow
		}
	case "rate_limit_error", "rate_limit_exceeded", "rate_limit", "slow_down":
		category = publicmodel.ErrorRateLimit
	case "overloaded_error", "server_error", "api_error", "service_unavailable":
		category = publicmodel.ErrorUnavailable
	default:
		switch {
		case status == 429:
			category = publicmodel.ErrorRateLimit
		case status == 408 || status == 504:
			category = publicmodel.ErrorTimeout
		case status >= 500:
			category = publicmodel.ErrorUnavailable
		case status == 401 || status == 403:
			category = publicmodel.ErrorAuthentication
		case status >= 400:
			category = publicmodel.ErrorInvalidRequest
		}
	}
	return &publicmodel.RequestError{Category: category, StatusCode: status, Code: code}
}

func ProviderPayloadError(status int, body []byte) *publicmodel.RequestError {
	var payload struct {
		Code  string `json:"code"`
		Type  string `json:"type"`
		Error struct {
			Code    string `json:"code"`
			Type    string `json:"type"`
			Param   string `json:"param"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &payload)
	code := payload.Error.Code
	if code == "" && payload.Error.Type == "" {
		code = payload.Code
	}
	if code == "" {
		code = payload.Error.Type
	}
	code = safeRequestCode(code)
	err := RequestFailure(status, code)
	err.Parameter = safeRequestParameter(payload.Error.Param)
	if err.Parameter == "" {
		if match := missingParameterPattern.FindStringSubmatch(payload.Error.Message); len(match) == 2 {
			err.Parameter = safeRequestParameter(match[1])
		}
	}
	if err.Category == publicmodel.ErrorInvalidRequest && isContextWindowMessage(payload.Error.Message) {
		err.Category = publicmodel.ErrorContextWindow
	}
	if typed := RequestFailure(0, payload.Error.Type); typed.Category == publicmodel.ErrorQuota || typed.Category == publicmodel.ErrorAuthentication {
		err.Category = typed.Category
	}
	// Preserve capability negotiation without storing arbitrary provider messages.
	if payload.Error.Param == "context_management" || strings.Contains(payload.Error.Message, "context_management") || strings.Contains(payload.Error.Message, "compact_threshold") {
		err.Cause = errors.New("unsupported context_management")
	}
	return err
}

func safeRequestCode(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > 256 || !requestCodePattern.MatchString(value) {
		return ""
	}
	return value
}

func safeRequestParameter(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > 256 || !requestParameterPattern.MatchString(value) {
		return ""
	}
	return value
}

func retryAfter(value string, now time.Time) time.Duration {
	if seconds, err := strconv.ParseInt(strings.TrimSpace(value), 10, 32); err == nil && seconds >= 0 {
		return time.Duration(seconds) * time.Second
	}
	if date, err := http.ParseTime(value); err == nil && date.After(now) {
		return date.Sub(now)
	}
	return 0
}

func AnnotateRequestError(response *http.Response, err error) error {
	var requestErr *publicmodel.RequestError
	if !errors.As(err, &requestErr) {
		return err
	}
	copy := *requestErr
	if copy.RequestID == "" {
		copy.RequestID = response.Header.Get("x-request-id")
		if copy.RequestID == "" {
			copy.RequestID = response.Header.Get("request-id")
		}
	}
	if copy.RetryAfter == 0 {
		copy.RetryAfter = retryAfter(response.Header.Get("Retry-After"), time.Now())
	}
	return &copy
}

func TransportError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return err
	}
	var requestErr *publicmodel.RequestError
	if errors.As(err, &requestErr) {
		return requestErr
	}
	// Errors from the HTTP client and response stream are connection or proxy
	// failures, not malformed model data; stream decoders report protocol errors.
	category := publicmodel.ErrorNetwork
	var network net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		category = publicmodel.ErrorTimeout
	case permanentTransportError(err):
		category = publicmodel.ErrorInvalidRequest
	case errors.As(err, &network):
		if network.Timeout() {
			category = publicmodel.ErrorTimeout
		}
	}
	var op *net.OpError
	unsent := errors.As(err, &op) && op.Op == "dial"
	return &publicmodel.RequestError{Category: category, Cause: err, Unsent: unsent}
}

// ProtocolError reports model wire data that cannot be decoded or violates the
// selected protocol. IO failures are classified before they reach this helper.
func ProtocolError(code string, cause error) error {
	return &publicmodel.RequestError{Category: publicmodel.ErrorProtocol, Code: code, Cause: cause}
}

func permanentTransportError(err error) bool {
	var certificate *tls.CertificateVerificationError
	var unknownAuthority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var invalidCertificate x509.CertificateInvalidError
	var systemRoots x509.SystemRootsError
	return errors.As(err, &certificate) || errors.As(err, &unknownAuthority) ||
		errors.As(err, &hostname) || errors.As(err, &invalidCertificate) ||
		errors.As(err, &systemRoots)
}

func ResponseFailure(responseError *publicmodel.ResponseError) *publicmodel.RequestError {
	failure := RequestFailure(0, responseError.Code)
	if strings.Contains(responseError.Message, "context_management") || strings.Contains(responseError.Message, "compact_threshold") {
		failure.Cause = errors.New("unsupported context_management")
	}
	return failure
}

func isContextWindowCode(code string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "context_length_exceeded", "context_window_exceeded", "string_above_max_length":
		return true
	}
	return false
}

func isContextWindowMessage(message string) bool {
	message = strings.ToLower(message)
	for _, marker := range []string{
		"context length", "context window", "maximum context", "prompt is too long",
		"too many tokens", "input length", "reduce the length",
	} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

// IsContextWindowError reports whether a request failed because the provider
// rejected its input as larger than the context window. Automatic compaction
// uses it to recover once before failing the turn.
func IsContextWindowError(err error) bool {
	var requestErr *publicmodel.RequestError
	return errors.As(err, &requestErr) && requestErr.Category == publicmodel.ErrorContextWindow
}
