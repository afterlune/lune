package model

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrorCategory classifies a request failure without retaining provider payloads.
type ErrorCategory string

const (
	ErrorRateLimit      ErrorCategory = "rate_limit"
	ErrorUnavailable    ErrorCategory = "unavailable"
	ErrorNetwork        ErrorCategory = "network"
	ErrorTimeout        ErrorCategory = "timeout"
	ErrorAuthentication ErrorCategory = "authentication"
	ErrorInvalidRequest ErrorCategory = "invalid_request"
	ErrorQuota          ErrorCategory = "quota"
	ErrorProtocol       ErrorCategory = "protocol"
	ErrorContextWindow  ErrorCategory = "context_window"
	ErrorUnknown        ErrorCategory = "unknown"
)

// RequestError lets providers describe failures to the runtime. Providers should
// disable their own retries: the runtime owns attempts and their shared deadline.
type RequestError struct {
	// Unsent requires positive evidence that no model request left the transport.
	Unsent bool
	// Ambiguous marks a disconnected transport after a possible provider accept.
	Ambiguous  bool
	Category   ErrorCategory
	StatusCode int
	Code       string
	Parameter  string
	RequestID  string
	RetryAfter time.Duration
	Cause      error
}

func (e *RequestError) Error() string {
	details := make([]string, 0, 3)
	if e.StatusCode > 0 {
		details = append(details, fmt.Sprintf("HTTP %d", e.StatusCode))
	}
	if e.Code != "" {
		details = append(details, e.Code)
	}
	if e.Parameter != "" {
		details = append(details, "field "+e.Parameter)
	}
	if len(details) == 0 {
		return fmt.Sprintf("model request failed: %s", e.Category)
	}
	return fmt.Sprintf("model request failed: %s (%s)", e.Category, strings.Join(details, "; "))
}

func (e *RequestError) Unwrap() error { return e.Cause }

func (e *RequestError) Retryable() bool {
	switch e.Category {
	case ErrorRateLimit, ErrorUnavailable, ErrorNetwork, ErrorTimeout:
		return true
	default:
		return false
	}
}

// Failure is safe to persist and excludes the underlying error and response body.
type Failure struct {
	Unsent         bool          `json:"unsent,omitempty"`
	Source         string        `json:"source,omitempty"`
	Automatic      bool          `json:"automatic,omitempty"`
	Mode           string        `json:"mode,omitempty"`
	Uncertain      int           `json:"uncertain,omitempty"`
	ServerUntil    time.Time     `json:"server_until,omitzero"`
	Category       ErrorCategory `json:"category"`
	StatusCode     int           `json:"status_code,omitempty"`
	Code           string        `json:"code,omitempty"`
	Parameter      string        `json:"parameter,omitempty"`
	RequestID      string        `json:"request_id,omitempty"`
	Attempts       int           `json:"attempts"`
	StreamStarted  bool          `json:"stream_started,omitempty"`
	RetryNotBefore time.Time     `json:"retry_not_before,omitempty"`
}

// CompactionFailureReason returns a safe explanation without provider text or user data.
func CompactionFailureReason(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) {
		return "cancelled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "request timed out"
	}
	var request *RequestError
	if errors.As(err, &request) {
		if request.Code == "validation_error" && request.Parameter == "input" {
			return "provider rejected input (validation_error, field input)"
		}
		switch request.Category {
		case ErrorAuthentication:
			return "provider authentication failed"
		case ErrorRateLimit:
			return "provider rate limit reached"
		case ErrorQuota:
			return "provider quota exhausted"
		case ErrorContextWindow:
			return "input exceeds the model context window"
		case ErrorNetwork:
			return "network request failed"
		case ErrorTimeout:
			return "provider request timed out"
		}
		if request.StatusCode >= 400 && request.StatusCode <= 599 {
			return fmt.Sprintf("provider returned HTTP %d", request.StatusCode)
		}
		return "provider request failed"
	}
	text := err.Error()
	switch {
	case strings.Contains(text, "compaction settlement pending"):
		return "settlement pending. Retry /compact to finish without repeating completed requests"
	case strings.Contains(text, "execution token budget exhausted"):
		return "execution token budget exhausted"
	case strings.Contains(text, "task is paused"):
		return "session has a paused task"
	case strings.Contains(text, "task is running"), strings.Contains(text, "already running"):
		return "session is busy"
	case strings.Contains(text, "save compacted context"):
		return "could not save compacted context"
	case strings.Contains(text, "empty summary"), strings.Contains(text, "summary is empty"):
		return "model returned an empty summary"
	case strings.Contains(text, "incomplete model response"), strings.Contains(text, "incomplete provider compaction"):
		return "model returned an incomplete response"
	case strings.Contains(text, "no response"):
		return "model returned no response"
	case strings.Contains(text, "structured compaction"), strings.Contains(text, "structured tool-result"), strings.Contains(text, "unexpected result key"):
		return "model returned an invalid summary"
	case strings.Contains(text, "hard budget"), strings.Contains(text, "did not reduce"), strings.Contains(text, "above the"):
		return "summary did not fit the context budget"
	case strings.Contains(text, "single exchange exceeds summary budget"):
		return "one tool exchange exceeds the summary budget"
	case strings.Contains(text, "input-token budget"):
		return "no input budget available"
	case strings.Contains(text, "provider compaction"), strings.Contains(text, "compact response"):
		return "provider could not compact the context"
	default:
		return "could not compact this session"
	}
}
