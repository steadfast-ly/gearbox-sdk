package gearbox

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestResponseCap(t *testing.T) {
	body := strings.Repeat(" ", 64) + callJSON("succeeded")
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}, WithMaxResponseBytes(32))

	_, err := client.GetCall(context.Background(), "abc")
	if err == nil {
		t.Fatal("a response over the cap decoded")
	}
	if !strings.Contains(err.Error(), "WithMaxResponseBytes") {
		t.Fatalf("error does not name the option: %v", err)
	}
	if strings.Contains(err.Error(), "unexpected EOF") {
		t.Fatalf("error reports a truncation instead of the cap: %v", err)
	}

	raised := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}, WithMaxResponseBytes(len(body)))
	if _, err := raised.GetCall(context.Background(), "abc"); err != nil {
		t.Fatalf("a response at the raised cap failed: %v", err)
	}
}

func TestBackoffJitter(t *testing.T) {
	client, err := New("https://gearbox", StaticToken("token"),
		WithBackoff(100*time.Millisecond, 10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	client.randFloat = func() float64 { return 0.5 }

	if got := client.backoffFor(0, nil); got != 75*time.Millisecond {
		t.Fatalf("attempt 0 = %v, want 75ms", got)
	}
	if got := client.backoffFor(1, nil); got != 150*time.Millisecond {
		t.Fatalf("attempt 1 = %v, want 150ms", got)
	}
	withHint := func(hint string) *http.Response {
		return &http.Response{Header: http.Header{"Retry-After": {hint}}}
	}
	if got := client.backoffFor(0, withHint("2")); got != 2*time.Second {
		t.Fatalf("Retry-After 2 = %v, want 2s exactly", got)
	}
	if got := client.backoffFor(0, withHint("0")); got != 75*time.Millisecond {
		t.Fatalf("Retry-After 0 = %v, want the jittered backoff", got)
	}
}

func TestWaitCallJitter(t *testing.T) {
	var requests atomic.Int32
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		state := "running"
		if requests.Add(1) > 1 {
			state = "succeeded"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, callJSON(state))
	}, WithPollInterval(100*time.Millisecond, 10*time.Second))
	client.randFloat = func() float64 { return 0.5 }
	var delays []time.Duration
	client.sleep = func(_ context.Context, delay time.Duration) error {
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
	if len(delays) != 1 || delays[0] != 75*time.Millisecond {
		t.Fatalf("delays = %v, want [75ms]", delays)
	}
}

func TestWaitCallRetriesTransientErrors(t *testing.T) {
	t.Run("5xx problem", func(t *testing.T) {
		var requests atomic.Int32
		client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/problem+json")
			if requests.Add(1) == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, `{"type":"`+TypeURI("internal")+`","title":"Internal","status":500}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, callJSON("succeeded"))
		}, WithRetries(0))
		client.sleep = func(context.Context, time.Duration) error { return nil }
		call, err := client.WaitCall(context.Background(), "abc")
		if err != nil {
			t.Fatal(err)
		}
		if call.State != CallStateSucceeded || requests.Load() != 2 {
			t.Fatalf("state = %q, requests = %d", call.State, requests.Load())
		}
	})

	t.Run("transport error", func(t *testing.T) {
		transport := &failOnceTransport{base: http.DefaultTransport}
		client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, callJSON("succeeded"))
		}, WithTransport(transport), WithRetries(0))
		client.sleep = func(context.Context, time.Duration) error { return nil }
		call, err := client.WaitCall(context.Background(), "abc")
		if err != nil {
			t.Fatal(err)
		}
		if call.State != CallStateSucceeded || transport.count() != 2 {
			t.Fatalf("state = %q, transport calls = %d", call.State, transport.count())
		}
	})

	t.Run("4xx problem ends the wait", func(t *testing.T) {
		var requests atomic.Int32
		client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"type":"`+TypeURI("not_found")+`","title":"Not found","status":404}`)
		}, WithRetries(0))
		_, err := client.WaitCall(context.Background(), "abc")
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("error = %v", err)
		}
		if requests.Load() != 1 {
			t.Fatalf("requests = %d", requests.Load())
		}
	})
}

func TestCreateCallReturnsKeyOnError(t *testing.T) {
	keys := make(chan string, 1)
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		keys <- r.Header.Get("Idempotency-Key")
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"type":"`+TypeURI("idempotency_conflict")+`","title":"Conflict","status":409}`)
	})

	result, err := client.CreateCall(context.Background(), minimalRequest())
	if result == nil {
		t.Fatal("CreateCall returned no result with the key")
	}
	if result.IdempotencyKey == "" {
		t.Fatal("the result carries no idempotency key")
	}
	if result.Call != nil {
		t.Fatal("a failed create returned a Call")
	}
	if result.StatusCode != http.StatusConflict {
		t.Fatalf("status = %d", result.StatusCode)
	}
	if !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("error = %v", err)
	}
	if sent := <-keys; sent != result.IdempotencyKey {
		t.Fatalf("sent key %q, result key %q", sent, result.IdempotencyKey)
	}

	network := testClient(t, func(http.ResponseWriter, *http.Request) {
		t.Fatal("the request reached the server")
	}, WithTransport(&failOnceTransport{base: http.DefaultTransport}), WithRetries(0))
	result, err = network.CreateCall(context.Background(), minimalRequest())
	if result == nil || result.IdempotencyKey == "" || err == nil {
		t.Fatalf("a network failure lost the key: result = %+v, err = %v", result, err)
	}
}

func TestRunKeepsTheKeyThroughAFailedSyncWait(t *testing.T) {
	var posts, requests atomic.Int32
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		if r.Method == http.MethodPost {
			posts.Add(1)
			w.Header().Set("Location", "/v1/calls/call-1")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"type":"`+TypeURI("unavailable")+`","title":"Unavailable","status":503,"call_id":"11111111-1111-4111-8111-111111111111"}`)
			return
		}
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, callJSON("succeeded"))
	})

	result, err := client.Run(context.Background(), minimalRequest())
	if err != nil {
		t.Fatal(err)
	}
	if result.IdempotencyKey == "" {
		t.Fatal("Run discarded the key")
	}
	if result.Call == nil || result.Call.State != CallStateSucceeded {
		t.Fatalf("call = %+v", result.Call)
	}
	if posts.Load() != 1 {
		t.Fatalf("POST requests = %d, want no retry", posts.Load())
	}
	if requests.Load() != 1 {
		t.Fatalf("GET requests = %d", requests.Load())
	}
	if result.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want the returned Call's 200", result.StatusCode)
	}
}

func TestCancelSessionDedupesCalls(t *testing.T) {
	var requests atomic.Int32
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if requests.Add(1) == 1 {
			_, _ = io.WriteString(w, `{"cancelled":1,"calls":[`+callJSON("running")+`],"more":true}`)
			return
		}
		_, _ = io.WriteString(w, `{"cancelled":1,"calls":[`+callJSON("cancelled")+`],"more":false}`)
	})

	result, err := client.CancelSession(context.Background(), "session-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Calls) != 1 {
		t.Fatalf("Calls = %+v, want one entry deduped by id", result.Calls)
	}
	if result.Calls[0].State != CallStateCancelled {
		t.Fatalf("state = %q, want the last state", result.Calls[0].State)
	}
	if result.Cancelled != 2 {
		t.Fatalf("Cancelled = %d", result.Cancelled)
	}
}
