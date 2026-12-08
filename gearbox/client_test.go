package gearbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testCallJSON = `{"id":"11111111-1111-4111-8111-111111111111","state":%q,"charge":0,"ambiguous":false,"flags":[],"resolved":{"chain":[],"catalog_revision":"r1","price_revision":"p1"},"attempts":[]}`

func callJSON(state string) string {
	return fmt.Sprintf(testCallJSON, state)
}

func minimalRequest() *CallRequest {
	model := Alias("claude")
	text := "hello"
	return &CallRequest{
		Model: model,
		Messages: []Message{{
			Role:    MessageRoleUser,
			Content: []ContentBlock{{Type: ContentBlockTypeText, Text: &text}},
		}},
	}
}

func testClient(t *testing.T, handler http.HandlerFunc, opts ...Option) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	options := []Option{
		WithBackoff(time.Millisecond, time.Millisecond),
		WithPollInterval(time.Millisecond, 2*time.Millisecond),
	}
	options = append(options, opts...)
	client, err := New(server.URL, StaticToken("test-token"), options...)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

type recorder struct {
	mu     sync.Mutex
	values []string
}

func (r *recorder) add(value string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.values = append(r.values, value)
}

func (r *recorder) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string{}, r.values...)
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.values)
}

func TestCreateCallSync(t *testing.T) {
	var keys, auths recorder
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/calls" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		keys.add(r.Header.Get("Idempotency-Key"))
		auths.add(r.Header.Get("Authorization"))
		if got := r.Header.Get("Gearbox-Credentials"); got != `anthropic="sk-ant";type="api-key"` {
			t.Errorf("Gearbox-Credentials = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, callJSON("succeeded"))
	}, WithCredentials(Credentials{"anthropic": APIKey("sk-ant")}))

	result, err := client.CreateCall(context.Background(), minimalRequest())
	if err != nil {
		t.Fatal(err)
	}
	if result.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", result.StatusCode)
	}
	if result.Call.State != CallStateSucceeded {
		t.Fatalf("state = %q", result.Call.State)
	}
	if result.IdempotencyKey == "" || keys.all()[0] != result.IdempotencyKey {
		t.Fatalf("returned key %q, sent %q", result.IdempotencyKey, keys.all())
	}
	if got := auths.all()[0]; got != "Bearer test-token" {
		t.Fatalf("Authorization = %q", got)
	}
}

func TestCreateCallAsync(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, callJSON("running"))
	})
	result, err := client.CreateCall(context.Background(), minimalRequest())
	if err != nil {
		t.Fatal(err)
	}
	if result.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d", result.StatusCode)
	}
	if result.Call.State != CallStateRunning {
		t.Fatalf("state = %q", result.Call.State)
	}
}

func TestCreateCallUsesSuppliedKey(t *testing.T) {
	var keys recorder
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		keys.add(r.Header.Get("Idempotency-Key"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, callJSON("succeeded"))
	})
	result, err := client.CreateCall(context.Background(), minimalRequest(), WithIdempotencyKey("caller-key"))
	if err != nil {
		t.Fatal(err)
	}
	if got := keys.all()[0]; got != "caller-key" {
		t.Fatalf("Idempotency-Key = %q", got)
	}
	if result.IdempotencyKey != "caller-key" {
		t.Fatalf("returned key = %q", result.IdempotencyKey)
	}
}

func TestCreateCallRetriesWithTheSameKey(t *testing.T) {
	var keys recorder
	var attempts atomic.Int32
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		keys.add(r.Header.Get("Idempotency-Key"))
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"type":"`+TypeURI("internal")+`","title":"Internal","status":500}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, callJSON("succeeded"))
	})
	result, err := client.CreateCall(context.Background(), minimalRequest())
	if err != nil {
		t.Fatal(err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d", attempts.Load())
	}
	sent := keys.all()
	if len(sent) != 2 || sent[0] != sent[1] {
		t.Fatalf("keys = %v", sent)
	}
	if result.IdempotencyKey != sent[0] {
		t.Fatalf("returned key %q, sent %q", result.IdempotencyKey, sent)
	}
}

func TestCreateCallRetriesRateLimit(t *testing.T) {
	var attempts atomic.Int32
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, callJSON("succeeded"))
	})
	if _, err := client.CreateCall(context.Background(), minimalRequest()); err != nil {
		t.Fatal(err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d", attempts.Load())
	}
}

type failOnceTransport struct {
	mu    sync.Mutex
	calls int
	keys  recorder
	base  http.RoundTripper
}

func (f *failOnceTransport) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *failOnceTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	f.calls++
	call := f.calls
	f.mu.Unlock()
	f.keys.add(r.Header.Get("Idempotency-Key"))
	if call == 1 {
		return nil, errors.New("connection reset")
	}
	return f.base.RoundTrip(r)
}

func TestCreateCallRetriesNetworkError(t *testing.T) {
	var sent recorder
	transport := &failOnceTransport{base: http.DefaultTransport}
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		sent.add(r.Header.Get("Idempotency-Key"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, callJSON("succeeded"))
	}, WithTransport(transport))

	result, err := client.CreateCall(context.Background(), minimalRequest())
	if err != nil {
		t.Fatal(err)
	}
	attempted := transport.keys.all()
	if len(attempted) != 2 || attempted[0] != attempted[1] {
		t.Fatalf("attempt keys = %v", attempted)
	}
	if got := sent.all(); len(got) != 1 || got[0] != attempted[0] {
		t.Fatalf("server keys = %v, attempted %v", got, attempted)
	}
	if result.IdempotencyKey != attempted[0] {
		t.Fatalf("returned key %q, attempted %v", result.IdempotencyKey, attempted)
	}
}

func TestUnsafePostIsNotRetried(t *testing.T) {
	var attempts atomic.Int32
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	})
	resp, err := client.do(context.Background(), request{method: http.MethodPost, url: client.endpoint("v1", "calls")})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if attempts.Load() != 1 {
		t.Fatalf("attempts = %d", attempts.Load())
	}
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}

func TestCreateCallDecodesProblem(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"type":"`+TypeURI("idempotency_conflict")+
			`","title":"Conflict","status":409,"detail":"key reused","call_id":"call-1"}`)
	})
	_, err := client.CreateCall(context.Background(), minimalRequest())
	if !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("errors.Is(idempotency_conflict) = false: %v", err)
	}
	var problem *Error
	if !errors.As(err, &problem) {
		t.Fatalf("error is not *Error: %T", err)
	}
	if problem.Status != http.StatusConflict || problem.Detail != "key reused" || problem.CallID != "call-1" {
		t.Fatalf("problem = %+v", problem)
	}
}

func TestCreateCallDecodesFailedWait(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "/v1/calls/call-1")
		w.Header().Set("Retry-After", "7")
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"type":"`+TypeURI("unavailable")+
			`","title":"Unavailable","status":503,"detail":"wait failed","call_id":"call-1"}`)
	}, WithRetries(0))
	_, err := client.CreateCall(context.Background(), minimalRequest())
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("errors.Is(unavailable) = false: %v", err)
	}
	var problem *Error
	if !errors.As(err, &problem) {
		t.Fatalf("error is not *Error: %T", err)
	}
	if problem.CallID != "call-1" || problem.Location != "/v1/calls/call-1" {
		t.Fatalf("problem = %+v", problem)
	}
	if problem.RetryAfter != 7*time.Second {
		t.Fatalf("RetryAfter = %v", problem.RetryAfter)
	}
}

func TestTokenSourceIsReadPerRequest(t *testing.T) {
	var auths recorder
	var count atomic.Int32
	source := func(context.Context) (string, error) {
		return fmt.Sprintf("token-%d", count.Add(1)), nil
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auths.add(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, callJSON("succeeded"))
	}))
	t.Cleanup(server.Close)
	client, err := New(server.URL, source)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := client.CreateCall(context.Background(), minimalRequest()); err != nil {
			t.Fatal(err)
		}
	}
	got := auths.all()
	if len(got) != 2 || got[0] != "Bearer token-1" || got[1] != "Bearer token-2" {
		t.Fatalf("Authorization headers = %v", got)
	}
}

func TestTokenFileIsReread(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("token-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var auths recorder
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auths.add(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, callJSON("succeeded"))
	}))
	t.Cleanup(server.Close)
	client, err := New(server.URL, TokenFile(path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.CreateCall(context.Background(), minimalRequest()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("token-2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CreateCall(context.Background(), minimalRequest()); err != nil {
		t.Fatal(err)
	}
	got := auths.all()
	if len(got) != 2 || got[0] != "Bearer token-1" || got[1] != "Bearer token-2" {
		t.Fatalf("Authorization headers = %v", got)
	}
}

func TestRedirectIsRefused(t *testing.T) {
	var requests atomic.Int32
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Location", "https://example.invalid/")
		w.WriteHeader(http.StatusFound)
	})
	_, err := client.CreateCall(context.Background(), minimalRequest())
	var problem *Error
	if !errors.As(err, &problem) || problem.Status != http.StatusFound {
		t.Fatalf("error = %v", err)
	}
	if requests.Load() != 1 {
		t.Fatalf("requests = %d", requests.Load())
	}
}

func TestNewValidatesBaseURL(t *testing.T) {
	for _, raw := range []string{
		"",
		"gearbox",
		"ftp://gearbox",
		"https://user:pass@gearbox",
		"https://gearbox?x=1",
		"https://gearbox#fragment",
	} {
		if _, err := New(raw, StaticToken("t")); err == nil {
			t.Fatalf("New(%q) accepted an invalid base URL", raw)
		}
	}
	if _, err := New("https://gearbox", nil); err == nil {
		t.Fatal("New accepted a nil token source")
	}
}

func TestGetCallContent(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("content"); got != "true" {
			t.Errorf("content = %q", got)
		}
		if got := r.Header.Get("On-Behalf-Of"); got != "user-1" {
			t.Errorf("On-Behalf-Of = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, callJSON("succeeded"))
	})
	if _, err := client.GetCall(context.Background(), "abc", WithContent(), WithOnBehalfOf("user-1")); err != nil {
		t.Fatal(err)
	}
}

func TestWaitCallPollsToTerminal(t *testing.T) {
	var requests atomic.Int32
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		state := "running"
		if requests.Add(1) >= 3 {
			state = "succeeded"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, callJSON(state))
	})
	call, err := client.WaitCall(context.Background(), "abc")
	if err != nil {
		t.Fatal(err)
	}
	if call.State != CallStateSucceeded {
		t.Fatalf("state = %q", call.State)
	}
	if requests.Load() != 3 {
		t.Fatalf("requests = %d", requests.Load())
	}
}

func TestWaitCallHonoursRetryAfter(t *testing.T) {
	var requests atomic.Int32
	var delays []time.Duration
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, callJSON("succeeded"))
	}, WithRetries(0))
	client.sleep = func(ctx context.Context, delay time.Duration) error {
		delays = append(delays, delay)
		return nil
	}
	call, err := client.WaitCall(context.Background(), "abc")
	if err != nil {
		t.Fatal(err)
	}
	if call.State != CallStateSucceeded {
		t.Fatalf("state = %q", call.State)
	}
	if len(delays) != 1 || delays[0] != 7*time.Second {
		t.Fatalf("delays = %v", delays)
	}
}

func TestWaitCallStopsOnContextCancellation(t *testing.T) {
	// The wait reports the cancellation the way sleepContext does; the context
	// itself stays live, so an implementation that ignores the wait's error
	// polls again and returns the Call the second request answers.
	ctx := context.Background()
	var requests atomic.Int32
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		state := "running"
		if requests.Add(1) >= 2 {
			state = "succeeded"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, callJSON(state))
	})
	client.sleep = func(got context.Context, _ time.Duration) error {
		if got != ctx {
			t.Errorf("WaitCall passed a different context to the wait")
		}
		return context.Canceled
	}
	_, err := client.WaitCall(ctx, "abc")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v", err)
	}
	if requests.Load() != 1 {
		t.Fatalf("requests = %d", requests.Load())
	}
}

func TestCancelSessionLoopsWhileMore(t *testing.T) {
	var requests atomic.Int32
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if requests.Add(1) == 1 {
			_, _ = io.WriteString(w, `{"cancelled":2,"calls":[],"more":true}`)
			return
		}
		_, _ = io.WriteString(w, `{"cancelled":1,"calls":[],"more":false}`)
	})
	result, err := client.CancelSession(context.Background(), "session-1")
	if err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 2 {
		t.Fatalf("requests = %d", requests.Load())
	}
	if result.Cancelled != 3 || result.More {
		t.Fatalf("result = %+v", result)
	}
}

func TestCancelSessionPageBound(t *testing.T) {
	var requests atomic.Int32
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"cancelled":1,"calls":[],"more":true}`)
	})
	result, err := client.CancelSession(context.Background(), "session-1", WithMaxPages(2))
	if !errors.Is(err, ErrCancelSessionIncomplete) {
		t.Fatalf("error = %v", err)
	}
	if requests.Load() != 2 {
		t.Fatalf("requests = %d", requests.Load())
	}
	if result.Cancelled != 2 || !result.More {
		t.Fatalf("result = %+v", result)
	}
}

func TestCancelSessionStopsOnContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var requests atomic.Int32
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"cancelled":1,"calls":[],"more":true}`)
		cancel()
	})
	_, err := client.CancelSession(ctx, "session-1", WithMaxPages(3))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v", err)
	}
	if requests.Load() != 1 {
		t.Fatalf("requests = %d", requests.Load())
	}
}

func TestGetSessionAndCancelCall(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sessions/session-1":
			_, _ = io.WriteString(w, `{"id":"session-1","count":1,"charge":5,"states":{"succeeded":1}}`)
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/calls/call-1":
			_, _ = io.WriteString(w, callJSON("cancelled"))
		default:
			http.NotFound(w, r)
		}
	})
	session, err := client.GetSession(context.Background(), "session-1")
	if err != nil {
		t.Fatal(err)
	}
	if session.Count != 1 || session.Charge != 5 {
		t.Fatalf("session = %+v", session)
	}
	call, err := client.CancelCall(context.Background(), "call-1")
	if err != nil {
		t.Fatal(err)
	}
	if call.State != CallStateCancelled {
		t.Fatalf("state = %q", call.State)
	}
}

func TestRunPollsAfterAnAsyncAccept(t *testing.T) {
	var requests atomic.Int32
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, callJSON("running"))
			return
		}
		if requests.Add(1) == 1 {
			_, _ = io.WriteString(w, callJSON("running"))
			return
		}
		_, _ = io.WriteString(w, callJSON("succeeded"))
	})
	result, err := client.Run(context.Background(), minimalRequest())
	if err != nil {
		t.Fatal(err)
	}
	if result.Call.State != CallStateSucceeded {
		t.Fatalf("state = %q", result.Call.State)
	}
	if result.IdempotencyKey == "" {
		t.Fatal("Run discarded the idempotency key")
	}
}

func TestNewIdempotencyKeyIsUUIDv4(t *testing.T) {
	seen := make(map[string]bool)
	for range 64 {
		key, err := NewIdempotencyKey()
		if err != nil {
			t.Fatal(err)
		}
		if len(key) != 36 || key[8] != '-' || key[13] != '-' || key[18] != '-' || key[23] != '-' {
			t.Fatalf("key = %q", key)
		}
		if key[14] != '4' {
			t.Fatalf("version nibble = %q in %q", key[14], key)
		}
		if !strings.ContainsRune("89ab", rune(key[19])) {
			t.Fatalf("variant nibble = %q in %q", key[19], key)
		}
		if seen[key] {
			t.Fatalf("duplicate key %q", key)
		}
		seen[key] = true
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		value string
		want  time.Duration
		ok    bool
	}{
		{value: "3", want: 3 * time.Second, ok: true},
		{value: "0", want: 0, ok: true},
		{value: "-1", ok: false},
		{value: "soon", ok: false},
		{value: now.Add(5 * time.Second).Format(http.TimeFormat), want: 5 * time.Second, ok: true},
		{value: now.Add(-5 * time.Second).Format(http.TimeFormat), want: 0, ok: true},
	}
	for _, tt := range tests {
		got, ok := parseRetryAfter(tt.value, now)
		if ok != tt.ok || got != tt.want {
			t.Fatalf("parseRetryAfter(%q) = %v, %v; want %v, %v", tt.value, got, ok, tt.want, tt.ok)
		}
	}
}
