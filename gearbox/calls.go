package gearbox

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"time"
)

// CreateResult is what CreateCall answered: the Call (nil on failure), the
// idempotency key the request carried, and the HTTP status (200 for a terminal
// Call, 202 while it is running, or the refusal's status).
type CreateResult struct {
	Call           *Call
	IdempotencyKey string
	StatusCode     int
}

// CallOption configures one CreateCall.
type CallOption func(*callOptions)

type callOptions struct {
	idempotencyKey string
	credentials    Credentials
}

// WithIdempotencyKey reuses a caller-supplied key. Reuse it across retries and
// restarts to re-attach to the same Call instead of accepting a second one.
func WithIdempotencyKey(key string) CallOption {
	return func(o *callOptions) { o.idempotencyKey = key }
}

// WithCallCredentials overrides the client's credentials for this Call.
func WithCallCredentials(credentials Credentials) CallOption {
	return func(o *callOptions) { o.credentials = maps.Clone(credentials) }
}

// CreateCall accepts a Call. It generates a UUIDv4 idempotency key when the
// caller does not supply one and returns it with any error after that point, so
// a retry or a restarted worker can reuse it.
func (c *Client) CreateCall(ctx context.Context, req *CallRequest, opts ...CallOption) (*CreateResult, error) {
	if req == nil {
		return nil, errors.New("gearbox: nil CallRequest")
	}
	if req.Delivery != nil && *req.Delivery == CallRequestDeliveryStream {
		return nil, ErrStreamDelivery
	}
	var o callOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	key := o.idempotencyKey
	if key == "" {
		generated, err := NewIdempotencyKey()
		if err != nil {
			return nil, err
		}
		key = generated
	}
	result := &CreateResult{IdempotencyKey: key}
	body, err := json.Marshal(req)
	if err != nil {
		return result, fmt.Errorf("gearbox: encode request: %w", err)
	}

	header := http.Header{}
	credentials := o.credentials
	if credentials == nil {
		credentials = c.creds
	}
	if len(credentials) > 0 {
		value, err := credentials.header()
		if err != nil {
			return result, err
		}
		header.Set("Gearbox-Credentials", value)
	}

	resp, err := c.do(ctx, request{
		method:         http.MethodPost,
		url:            c.endpoint("v1", "calls"),
		body:           body,
		header:         header,
		idempotencyKey: key,
	})
	if err != nil {
		return result, err
	}
	defer resp.Body.Close()
	result.StatusCode = resp.StatusCode

	switch resp.StatusCode {
	case http.StatusOK, http.StatusAccepted:
		var call Call
		if err := c.decodeJSON(resp.Body, &call); err != nil {
			return result, err
		}
		result.Call = &call
		return result, nil
	default:
		return result, decodeProblem(resp)
	}
}

// GetCallOption configures one GetCall.
type GetCallOption func(*getCallOptions)

type getCallOptions struct {
	content    bool
	onBehalfOf string
}

// WithContent reads the stored request and response bodies through the
// Caller's Reader. It needs a Reader credential.
func WithContent() GetCallOption {
	return func(o *getCallOptions) { o.content = true }
}

// WithOnBehalfOf names the end user a content read is for.
func WithOnBehalfOf(principal string) GetCallOption {
	return func(o *getCallOptions) { o.onBehalfOf = principal }
}

// GetCall reads one Call.
func (c *Client) GetCall(ctx context.Context, id string, opts ...GetCallOption) (*Call, error) {
	var o getCallOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	endpoint := c.endpoint("v1", "calls", id)
	if o.content {
		endpoint += "?content=true"
	}
	header := http.Header{}
	if o.onBehalfOf != "" {
		header.Set("On-Behalf-Of", o.onBehalfOf)
	}
	resp, err := c.do(ctx, request{method: http.MethodGet, url: endpoint, header: header})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeProblem(resp)
	}
	var call Call
	if err := c.decodeJSON(resp.Body, &call); err != nil {
		return nil, err
	}
	return &call, nil
}

// WaitCall polls a Call until it reaches a terminal state. It retries
// transient transport errors and 429/5xx problems while ctx is live. A 3xx, a
// token-source failure, a complete-body decode error, the
// WithMaxResponseBytes error, a TLS/x509 failure and any other local error
// return at once. A truncated body is transient. A server Retry-After is
// honoured exactly; the client's own backoff is jittered.
func (c *Client) WaitCall(ctx context.Context, id string) (*Call, error) {
	delay := c.poll
	for {
		call, err := c.GetCall(ctx, id)
		if err == nil {
			if call.State.Terminal() {
				return call, nil
			}
			if sleepErr := c.sleep(ctx, c.jitter(delay)); sleepErr != nil {
				return nil, sleepErr
			}
			delay = nextDelay(delay, c.maxPoll)
			continue
		}

		if !retryableError(err) {
			return nil, err
		}
		var problem *Error
		if errors.As(err, &problem) && problem.RetryAfter > 0 {
			hint := min(problem.RetryAfter, maxRetryDelay)
			if sleepErr := c.sleep(ctx, hint); sleepErr != nil {
				return nil, sleepErr
			}
			delay = nextDelay(delay, c.maxPoll)
			continue
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if sleepErr := c.sleep(ctx, c.jitter(delay)); sleepErr != nil {
			return nil, sleepErr
		}
		delay = nextDelay(delay, c.maxPoll)
	}
}

// Run accepts a Call and follows it to a terminal state. The result carries the
// idempotency key whenever one was used; a failed sync wait that names its
// accepted Call is polled rather than returned as an error.
func (c *Client) Run(ctx context.Context, req *CallRequest, opts ...CallOption) (*CreateResult, error) {
	result, err := c.CreateCall(ctx, req, opts...)
	if err != nil {
		var problem *Error
		if errors.As(err, &problem) &&
			problem.Status == http.StatusServiceUnavailable &&
			errors.Is(err, ErrUnavailable) &&
			problem.CallID != "" &&
			problem.Location != "" {
			call, waitErr := c.WaitCall(ctx, problem.CallID)
			if waitErr != nil {
				return result, waitErr
			}
			result.Call = call
			result.StatusCode = http.StatusOK
			return result, nil
		}
		return result, err
	}
	if result.Call.State.Terminal() {
		return result, nil
	}
	call, waitErr := c.WaitCall(ctx, result.Call.Id.String())
	if waitErr != nil {
		return result, waitErr
	}
	result.Call = call
	result.StatusCode = http.StatusOK
	return result, nil
}

// CancelCall records a cancel intent for one Call. A terminal Call is answered
// unchanged.
func (c *Client) CancelCall(ctx context.Context, id string) (*Call, error) {
	resp, err := c.do(ctx, request{method: http.MethodDelete, url: c.endpoint("v1", "calls", id)})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeProblem(resp)
	}
	var call Call
	if err := c.decodeJSON(resp.Body, &call); err != nil {
		return nil, err
	}
	return &call, nil
}

var (
	errResponseCap = errors.New("gearbox: response exceeds the configured limit")
	errTokenSource = errors.New("gearbox: token source")
)

// retryableError reports whether repeating the request can fix err. It is a
// deny-list: a local, permanent failure is terminal, while a plain transport
// error, a truncated body and an HTTP/2 stream reset are retried. A problem is
// retryable only for 429 and 5xx.
func retryableError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if isTLSError(err) {
		return false
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
		return false
	}
	if errors.Is(err, errResponseCap) || errors.Is(err, errTokenSource) {
		return false
	}
	var decodeErr *decodeError
	if errors.As(err, &decodeErr) {
		return false
	}
	var problem *Error
	if errors.As(err, &problem) {
		return problem.Status == http.StatusTooManyRequests || problem.Status >= 500
	}
	return true
}

func isTLSError(err error) bool {
	var unknownAuthority x509.UnknownAuthorityError
	if errors.As(err, &unknownAuthority) {
		return true
	}
	var hostname x509.HostnameError
	if errors.As(err, &hostname) {
		return true
	}
	var invalid x509.CertificateInvalidError
	if errors.As(err, &invalid) {
		return true
	}
	var alert tls.AlertError
	if errors.As(err, &alert) {
		return true
	}
	var record tls.RecordHeaderError
	if errors.As(err, &record) {
		return true
	}
	var verification *tls.CertificateVerificationError
	return errors.As(err, &verification)
}

func nextDelay(delay, max time.Duration) time.Duration {
	if delay <= 0 || delay >= max {
		return delay
	}
	delay *= 2
	if delay > max {
		delay = max
	}
	return delay
}
