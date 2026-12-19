package gearbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/steadfast-ly/gearbox-sdk/internal/gen"
)

// StreamError is an error raised while opening or reading a stream. It carries
// the key, Call id and last cursor so the caller can replay or re-attach.
type StreamError struct {
	Err            error
	IdempotencyKey string
	CallID         string
	Cursor         string
}

// Error renders the stream error and its identifiers.
func (e *StreamError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.IdempotencyKey == "" && e.CallID == "" && e.Cursor == "" {
		return fmt.Sprintf("gearbox: stream: %v", e.Err)
	}
	return fmt.Sprintf("gearbox: stream: %v (idempotency key %q, call %q, cursor %q)", e.Err, e.IdempotencyKey, e.CallID, e.Cursor)
}

// Unwrap returns the underlying cause.
func (e *StreamError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Errors local to the streaming and stream-delivery paths.
var (
	ErrStreamDelivery      = errors.New("gearbox: delivery stream needs StreamCall")
	ErrStreamUsed          = errors.New("gearbox: stream already used")
	ErrStreamInterrupted   = errors.New("gearbox: stream interrupted before a terminal event")
	ErrStreamEventTooLarge = errors.New("gearbox: stream event exceeds the configured limit")
)

// ProblemBaseURI is the documentation root the contract's problem type URIs
// are built from.
const ProblemBaseURI = "https://steadfast-ly.github.io/gearbox-sdk/problems"

// TypeURI builds a problem type URI from its stable suffix.
func TypeURI(name string) string {
	return strings.TrimRight(ProblemBaseURI, "/") + "/" + strings.TrimLeft(name, "/")
}

// Error is an RFC 9457 problem document returned by the API.
type Error struct {
	Type     string
	Title    string
	Detail   string
	Instance string
	Status   int

	// Extensions carries the document's non-standard members, such as
	// `call_id` on a failed sync wait or `queue_depth` on a full queue.
	Extensions map[string]any
	// Location is the response's Location header, present on a failed sync
	// wait.
	Location string
	// CallID is the accepted Call's id when a failed sync wait carried one.
	CallID string
	// RetryAfter is the response's Retry-After hint, when it had a valid one.
	RetryAfter time.Duration
}

// Error renders the problem without its extensions or any request header.
func (e *Error) Error() string {
	if e == nil {
		return "<nil>"
	}
	title := e.Title
	if title == "" {
		title = http.StatusText(e.Status)
	}
	if e.Detail != "" {
		return fmt.Sprintf("%d %s: %s", e.Status, title, e.Detail)
	}
	return fmt.Sprintf("%d %s", e.Status, title)
}

// ProblemType returns the stable suffix of the problem's type URI.
func (e *Error) ProblemType() string {
	if e == nil {
		return ""
	}
	return gen.ProblemTypeName(e.Type)
}

// Is matches a sentinel problem type or another error that names one by the
// type URI's last segment. The suffix is the stable identifier the contract
// lists; the base URI is instance documentation and may move.
func (e *Error) Is(target error) bool {
	if e == nil || e.Type == "" {
		return false
	}
	if t, ok := target.(interface{ ProblemType() string }); ok {
		return e.ProblemType() == t.ProblemType()
	}
	return false
}

// problemType is the type of the errors.Is sentinels below.
type problemType string

func (p problemType) Error() string { return string(p) }

func (p problemType) ProblemType() string { return string(p) }

// The stable problem types the contract documents under x-problem-types.
var (
	ErrBodyTooLarge             = problemType("body_too_large")
	ErrBudgetExceeded           = problemType("budget_exceeded")
	ErrCapabilityUnavailable    = problemType("capability_unavailable")
	ErrContextExceeded          = problemType("context_exceeded")
	ErrCredentialExpired        = problemType("credential_expired")
	ErrCredentialHeaderTooLarge = problemType("credential_header_too_large")
	ErrCredentialMissing        = problemType("credential_missing")
	ErrForbidden                = problemType("forbidden")
	ErrIdempotencyConflict      = problemType("idempotency_conflict")
	ErrIdempotencyKeyMissing    = problemType("idempotency_key_missing")
	ErrInternal                 = problemType("internal")
	ErrMaxCostTooLow            = problemType("max_cost_too_low")
	ErrNotFound                 = problemType("not_found")
	ErrOperatorHeaderInvalid    = problemType("operator_header_invalid")
	ErrOperatorNotConsole       = problemType("operator_not_console")
	ErrOperatorRequired         = problemType("operator_required")
	ErrPolicyDenied             = problemType("policy_denied")
	ErrQueueFull                = problemType("queue_full")
	ErrRateLimited              = problemType("rate_limited")
	ErrRequestInvalid           = problemType("request_invalid")
	ErrSchemaInvalid            = problemType("schema_invalid")
	ErrSelectorUnavailable      = problemType("selector_unavailable")
	ErrSourceUnavailable        = problemType("source_unavailable")
	ErrUnauthenticated          = problemType("unauthenticated")
	ErrUnavailable              = problemType("unavailable")
	ErrUnsupported              = problemType("unsupported")
)

// problemSentinels is every sentinel, for the contract-equality test.
var problemSentinels = []problemType{
	ErrBodyTooLarge,
	ErrBudgetExceeded,
	ErrCapabilityUnavailable,
	ErrContextExceeded,
	ErrCredentialExpired,
	ErrCredentialHeaderTooLarge,
	ErrCredentialMissing,
	ErrForbidden,
	ErrIdempotencyConflict,
	ErrIdempotencyKeyMissing,
	ErrInternal,
	ErrMaxCostTooLow,
	ErrNotFound,
	ErrOperatorHeaderInvalid,
	ErrOperatorNotConsole,
	ErrOperatorRequired,
	ErrPolicyDenied,
	ErrQueueFull,
	ErrRateLimited,
	ErrRequestInvalid,
	ErrSchemaInvalid,
	ErrSelectorUnavailable,
	ErrSourceUnavailable,
	ErrUnauthenticated,
	ErrUnavailable,
	ErrUnsupported,
}

// decodeProblem reads an error response. A body that is not a problem document
// still yields an Error with the HTTP status; the body is never echoed, since a
// proxy in front of the API could put anything in it.
func decodeProblem(resp *http.Response) *Error {
	e := &Error{
		Status:   resp.StatusCode,
		Title:    http.StatusText(resp.StatusCode),
		Location: resp.Header.Get("Location"),
	}
	if hint, ok := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now()); ok {
		e.RetryAfter = hint
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	var raw map[string]json.RawMessage
	if json.Unmarshal(body, &raw) != nil {
		return e
	}
	decodeString(raw, "type", &e.Type)
	decodeString(raw, "title", &e.Title)
	decodeString(raw, "detail", &e.Detail)
	decodeString(raw, "instance", &e.Instance)
	if v, ok := raw["status"]; ok {
		var status int
		if json.Unmarshal(v, &status) == nil && status >= 400 && status <= 599 {
			e.Status = status
		}
	}
	for key, value := range raw {
		switch key {
		case "type", "title", "status", "detail", "instance":
			continue
		}
		var member any
		if json.Unmarshal(value, &member) != nil {
			continue
		}
		if e.Extensions == nil {
			e.Extensions = make(map[string]any, 2)
		}
		e.Extensions[key] = member
	}
	if callID, ok := e.Extensions["call_id"].(string); ok {
		e.CallID = callID
	}
	return e
}

func decodeString(raw map[string]json.RawMessage, key string, dst *string) {
	if value, ok := raw[key]; ok {
		_ = json.Unmarshal(value, dst)
	}
}
