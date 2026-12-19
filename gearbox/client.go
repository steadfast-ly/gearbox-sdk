// Package gearbox is the Go client for Gearbox, the LLM gateway that runs each
// Call -- one model request -- as a durable job.
package gearbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	mathrand "math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/steadfast-ly/gearbox-sdk/internal/gen"
)

const (
	defaultRetries    = 2
	defaultBackoff    = 200 * time.Millisecond
	defaultMaxBackoff = 5 * time.Second
	defaultPoll       = 500 * time.Millisecond
	defaultMaxPoll    = 5 * time.Second
	defaultUserAgent  = "gearbox-sdk-go"
	// defaultStreamIdleTimeout is three server keepalives (15 s each).
	defaultStreamIdleTimeout = 45 * time.Second
	// defaultMaxResponseBytes bounds a decoded response. It is generous because
	// a content read returns the stored request plus the answer, which can be
	// larger than the server's 16 MiB request cap.
	defaultMaxResponseBytes = 64 << 20
	// maxRetryDelay bounds what a Retry-After hint may ask a single retry to
	// wait. The contract calls the hint a backoff, not a promise.
	maxRetryDelay = time.Minute
)

// Client is a Gearbox Caller API client. It is safe for concurrent use.
type Client struct {
	base       string
	auth       TokenSource
	http       *http.Client
	transport  http.RoundTripper
	timeout    time.Duration
	creds      Credentials
	retries    int
	backoff    time.Duration
	maxBackoff time.Duration
	poll       time.Duration
	maxPoll    time.Duration
	userAgent  string
	sleep      func(context.Context, time.Duration) error
	randFloat  func() float64

	maxResponseBytes  int
	streamIdleTimeout time.Duration
}

// Option configures a Client.
type Option func(*Client)

// WithTransport replaces the HTTP transport. The client never follows a
// redirect, because the Authorization header must not travel to another URL.
func WithTransport(transport http.RoundTripper) Option {
	return func(c *Client) { c.transport = transport }
}

// WithTimeout bounds one HTTP exchange. A zero timeout leaves the deadline to
// the caller's context.
func WithTimeout(timeout time.Duration) Option {
	return func(c *Client) { c.timeout = timeout }
}

// WithRetries sets how many times a retryable request is repeated after the
// first attempt. Zero disables transport retries.
func WithRetries(retries int) Option {
	return func(c *Client) {
		if retries < 0 {
			retries = 0
		}
		c.retries = retries
	}
}

// WithBackoff sets the exponential backoff used between transport retries.
func WithBackoff(base, max time.Duration) Option {
	return func(c *Client) {
		if base > 0 {
			c.backoff = base
		}
		if max >= base && max > 0 {
			c.maxBackoff = max
		}
	}
}

// WithPollInterval sets the exponential interval WaitCall uses between polls.
func WithPollInterval(base, max time.Duration) Option {
	return func(c *Client) {
		if base > 0 {
			c.poll = base
		}
		if max >= base && max > 0 {
			c.maxPoll = max
		}
	}
}

// WithCredentials attaches supplied provider credentials to every CreateCall
// that does not override them.
func WithCredentials(credentials Credentials) Option {
	return func(c *Client) { c.creds = maps.Clone(credentials) }
}

// WithMaxResponseBytes bounds a decoded response body. The default is 64 MiB.
// A body over the bound returns an explicit error naming this option.
func WithMaxResponseBytes(limit int) Option {
	return func(c *Client) {
		if limit > 0 {
			c.maxResponseBytes = limit
		}
	}
}

// WithStreamIdleTimeout bounds the wait for response headers and for the next
// line of a stream. The default is 45 s, three keepalives.
func WithStreamIdleTimeout(timeout time.Duration) Option {
	return func(c *Client) {
		if timeout > 0 {
			c.streamIdleTimeout = timeout
		}
	}
}

// WithUserAgent replaces the User-Agent header.
func WithUserAgent(userAgent string) Option {
	return func(c *Client) {
		if userAgent != "" {
			c.userAgent = userAgent
		}
	}
}

// String renders the client without its credentials.
func (c Client) String() string {
	if c.base == "" {
		return "gearbox.Client{}"
	}
	return "gearbox.Client{base:" + c.base + "}"
}

// GoString renders the client without its credentials.
func (c Client) GoString() string { return c.String() }

// Format renders the client without its credentials for every verb.
func (c Client) Format(s fmt.State, _ rune) { _, _ = io.WriteString(s, c.String()) }

// LogValue renders the client without its credentials.
func (c Client) LogValue() slog.Value { return slog.StringValue(c.String()) }

// New returns a client for baseURL that authenticates with auth. The token
// source is called for every attempt, so a projected ServiceAccount token is
// re-read rather than cached.
func New(baseURL string, auth TokenSource, opts ...Option) (*Client, error) {
	if auth == nil {
		return nil, errors.New("gearbox: a token source is required")
	}
	base, err := normaliseBaseURL(baseURL)
	if err != nil {
		return nil, err
	}
	c := &Client{
		base:              base,
		auth:              auth,
		retries:           defaultRetries,
		backoff:           defaultBackoff,
		maxBackoff:        defaultMaxBackoff,
		poll:              defaultPoll,
		maxPoll:           defaultMaxPoll,
		userAgent:         defaultUserAgent,
		randFloat:         mathrand.Float64,
		maxResponseBytes:  defaultMaxResponseBytes,
		streamIdleTimeout: defaultStreamIdleTimeout,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	if len(c.creds) > 0 {
		if _, err := c.creds.header(); err != nil {
			return nil, err
		}
	}
	if c.transport == nil {
		c.transport = http.DefaultTransport
	}
	c.http = &http.Client{
		Transport: c.transport,
		Timeout:   c.timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	if c.sleep == nil {
		c.sleep = sleepContext
	}
	return c, nil
}

func normaliseBaseURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("gearbox: base URL %q: %w", raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("gearbox: base URL %q must be http or https", raw)
	}
	if u.Host == "" {
		return "", fmt.Errorf("gearbox: base URL %q has no host", raw)
	}
	if u.User != nil {
		return "", fmt.Errorf("gearbox: base URL %q must not contain userinfo", raw)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("gearbox: base URL %q must not contain a query or fragment", raw)
	}
	return strings.TrimRight(u.String(), "/"), nil
}

// endpoint joins static segments and path parameters. Each dynamic segment is
// escaped, so a Session id containing a slash cannot become a second segment.
func (c *Client) endpoint(segments ...string) string {
	var b strings.Builder
	b.WriteString(c.base)
	for _, segment := range segments {
		b.WriteByte('/')
		b.WriteString(url.PathEscape(segment))
	}
	return b.String()
}

type request struct {
	method         string
	url            string
	body           []byte
	header         http.Header
	idempotencyKey string
}

// do sends one logical request, retrying a network error or a 429/5xx when the
// request is safe to repeat. The body, headers and Idempotency-Key are built
// once, so every attempt carries the same key.
func (c *Client) do(ctx context.Context, r request) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		resp, err := c.attempt(ctx, r)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			if !retryableError(err) || attempt >= c.retries || !retryableRequest(r) {
				return nil, fmt.Errorf("gearbox: %s %s: %w", r.method, r.url, err)
			}
			if sleepErr := c.sleep(ctx, c.backoffFor(attempt, nil)); sleepErr != nil {
				return nil, sleepErr
			}
			continue
		}
		if !retryableStatus(resp.StatusCode) || !retryableRequest(r) || attempt >= c.retries {
			return resp, nil
		}
		retry, probeErr := c.retryableResponse(resp)
		if probeErr != nil {
			return nil, probeErr
		}
		if !retry {
			return resp, nil
		}
		delay := c.backoffFor(attempt, resp)
		drainAndClose(resp.Body)
		if sleepErr := c.sleep(ctx, delay); sleepErr != nil {
			return nil, sleepErr
		}
	}
}

func (c *Client) attempt(ctx context.Context, r request) (*http.Response, error) {
	var body io.Reader
	if r.body != nil {
		body = bytes.NewReader(r.body)
	}
	req, err := http.NewRequestWithContext(ctx, r.method, r.url, body)
	if err != nil {
		return nil, err
	}
	token, err := c.auth(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errTokenSource, err)
	}
	if token == "" {
		return nil, fmt.Errorf("%w: returned an empty token", errTokenSource)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json, application/problem+json")
	req.Header.Set("User-Agent", c.userAgent)
	if r.body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if r.idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", r.idempotencyKey)
	}
	for key, values := range r.header {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}
	return c.http.Do(req)
}

func retryableStatus(status int) bool {
	return status == http.StatusTooManyRequests || status >= 500
}

// retryableRequest keeps a POST without an idempotency key from being repeated:
// only a method that is idempotent by definition, or a request the server can
// deduplicate, may be sent twice.
func retryableRequest(r request) bool {
	switch r.method {
	case http.MethodGet, http.MethodHead, http.MethodPut, http.MethodDelete, http.MethodOptions:
		return true
	}
	return r.idempotencyKey != ""
}

// retryableResponse decides whether repeating a retryable status can help. It
// reads at most the configured response cap and restores the body for the
// caller. A probe read failure or an over-cap body is returned as an error,
// never treated as permission to retry. A problem that names an accepted Call
// (call_id) or points at it (Location), and a 429 budget_exceeded, are returned
// to the caller; queue_full, rate_limited and a plain 5xx retry.
func (c *Client) retryableResponse(resp *http.Response) (bool, error) {
	if resp.Header.Get("Location") != "" {
		return false, nil
	}
	if resp.Body == nil {
		return true, nil
	}
	limit := int64(c.maxResponseBytes)
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	_ = resp.Body.Close()
	if err != nil {
		return false, fmt.Errorf("gearbox: read error response: %w", err)
	}
	if int64(len(body)) > limit {
		return false, c.responseCapError()
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	var problem map[string]any
	if json.Unmarshal(body, &problem) != nil {
		return true, nil
	}
	if _, ok := problem["call_id"]; ok {
		return false, nil
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		if typ, ok := problem["type"].(string); ok && gen.ProblemTypeName(typ) == "budget_exceeded" {
			return false, nil
		}
	}
	return true, nil
}

func (c *Client) backoffFor(attempt int, resp *http.Response) time.Duration {
	delay := c.backoff
	for range attempt {
		if delay >= c.maxBackoff {
			break
		}
		delay *= 2
	}
	if delay > c.maxBackoff {
		delay = c.maxBackoff
	}
	if resp != nil {
		if hint, ok := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now()); ok {
			// A server hint is honoured as given; only the computed backoff
			// above it is jittered.
			if hint >= delay {
				delay = hint
			} else {
				delay = max(c.jitter(delay), hint)
			}
		} else {
			delay = c.jitter(delay)
		}
	} else {
		delay = c.jitter(delay)
	}
	if delay > maxRetryDelay {
		delay = maxRetryDelay
	}
	return delay
}

// jitter applies equal jitter to a computed delay. A server Retry-After never
// passes through here; the caller honours it exactly.
func (c *Client) jitter(delay time.Duration) time.Duration {
	if delay <= 0 {
		return delay
	}
	half := delay / 2
	return half + time.Duration(c.randFloat()*float64(half))
}

func drainAndClose(body io.ReadCloser) {
	if body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 64<<10))
	_ = body.Close()
}

func parseRetryAfter(value string, now time.Time) (time.Duration, bool) {
	if value == "" {
		return 0, false
	}
	if seconds, err := strconv.Atoi(strings.TrimSpace(value)); err == nil {
		if seconds < 0 {
			return 0, false
		}
		return time.Duration(seconds) * time.Second, true
	}
	if at, err := http.ParseTime(value); err == nil {
		delay := at.Sub(now)
		if delay < 0 {
			delay = 0
		}
		return delay, true
	}
	return 0, false
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (c *Client) responseCapError() error {
	return fmt.Errorf("%w: response exceeds the %d-byte limit; raise WithMaxResponseBytes", errResponseCap, c.maxResponseBytes)
}

func (c *Client) decodeJSON(r io.Reader, dst any) error {
	body, err := io.ReadAll(io.LimitReader(r, int64(c.maxResponseBytes)))
	if err != nil {
		return fmt.Errorf("gearbox: read response: %w", err)
	}
	if n, err := io.CopyN(io.Discard, r, 1); n > 0 {
		return c.responseCapError()
	} else if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("gearbox: read response: %w", err)
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return &decodeError{err: err}
	}
	return nil
}

// decodeError is a complete response body that is not the expected JSON. It is
// terminal; a truncated body is a read error, not a decodeError.
type decodeError struct{ err error }

func (e *decodeError) Error() string { return fmt.Sprintf("gearbox: decode response: %v", e.err) }
func (e *decodeError) Unwrap() error { return e.err }

// NewIdempotencyKey returns a UUIDv4 for an Idempotency-Key. A durable worker
// should generate and persist one before CreateCall, so a restart can re-attach
// with WithIdempotencyKey instead of accepting a second Call.
func NewIdempotencyKey() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("gearbox: generate idempotency key: %w", err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}
