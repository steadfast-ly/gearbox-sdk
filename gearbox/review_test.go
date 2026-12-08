package gearbox

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRunReturnsOtherProblemsWithCallID(t *testing.T) {
	t.Run("409 with call_id", func(t *testing.T) {
		var gets atomic.Int32
		client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				gets.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, callJSON("succeeded"))
				return
			}
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"type":"`+TypeURI("idempotency_conflict")+
				`","title":"Conflict","status":409,"call_id":"11111111-1111-4111-8111-111111111111"}`)
		})

		result, err := client.Run(context.Background(), minimalRequest())
		if !errors.Is(err, ErrIdempotencyConflict) {
			t.Fatalf("error = %v", err)
		}
		if result == nil || result.IdempotencyKey == "" {
			t.Fatalf("result = %+v", result)
		}
		if result.Call != nil {
			t.Fatalf("Run returned a Call for a 409: %+v", result.Call)
		}
		if result.StatusCode != http.StatusConflict {
			t.Fatalf("status = %d", result.StatusCode)
		}
		if gets.Load() != 0 {
			t.Fatalf("Run polled a 409: %d GETs", gets.Load())
		}
	})

	t.Run("503 without Location", func(t *testing.T) {
		var gets atomic.Int32
		client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				gets.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, callJSON("succeeded"))
				return
			}
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"type":"`+TypeURI("unavailable")+
				`","title":"Unavailable","status":503,"call_id":"11111111-1111-4111-8111-111111111111"}`)
		})

		result, err := client.Run(context.Background(), minimalRequest())
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("error = %v", err)
		}
		if result == nil || result.IdempotencyKey == "" || result.Call != nil {
			t.Fatalf("result = %+v", result)
		}
		if gets.Load() != 0 {
			t.Fatalf("Run polled a 503 without Location: %d GETs", gets.Load())
		}
	})
}

func TestCredentialsClonedAtConstruction(t *testing.T) {
	creds := Credentials{"anthropic": APIKey("first")}
	client, err := New("https://gearbox", StaticToken("token"), WithCredentials(creds))
	if err != nil {
		t.Fatal(err)
	}
	creds["anthropic"] = APIKey("second")
	creds["openai"] = APIKey("third")
	if len(client.creds) != 1 {
		t.Fatalf("client holds %d credentials", len(client.creds))
	}
	if client.creds["anthropic"] != APIKey("first") {
		t.Fatalf("client credential changed to %v", client.creds["anthropic"])
	}
}

func TestCredentialsClonedUnderRace(t *testing.T) {
	headers := make(chan string, 16)
	creds := Credentials{"anthropic": APIKey("first")}
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		headers <- r.Header.Get("Gearbox-Credentials")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, callJSON("succeeded"))
	}, WithCredentials(creds))

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 100 {
			creds["anthropic"] = APIKey("mutated")
		}
	}()
	for range 10 {
		if _, err := client.CreateCall(context.Background(), minimalRequest()); err != nil {
			t.Fatal(err)
		}
	}
	wg.Wait()
	for range 10 {
		if got := <-headers; got != `anthropic="first";type="api-key"` {
			t.Fatalf("Gearbox-Credentials = %q", got)
		}
	}
}

func TestCredentialsValidatedAtConstruction(t *testing.T) {
	for name, creds := range map[string]Credentials{
		"uppercase key": {"Anthropic": APIKey("v")},
		"empty value":   {"anthropic": APIKey("")},
		"empty type":    {"anthropic": {}},
	} {
		if _, err := New("https://gearbox", StaticToken("token"), WithCredentials(creds)); err == nil {
			t.Fatalf("%s: New accepted an invalid credential set", name)
		}
	}
}

func TestCallCredentialsAreClonedAndValidated(t *testing.T) {
	headers := make(chan string, 2)
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		headers <- r.Header.Get("Gearbox-Credentials")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, callJSON("succeeded"))
	})

	perCall := Credentials{"anthropic": APIKey("first")}
	if _, err := client.CreateCall(context.Background(), minimalRequest(), WithCallCredentials(perCall)); err != nil {
		t.Fatal(err)
	}
	perCall["anthropic"] = APIKey("second")
	if got := <-headers; got != `anthropic="first";type="api-key"` {
		t.Fatalf("Gearbox-Credentials = %q", got)
	}

	result, err := client.CreateCall(context.Background(), minimalRequest(),
		WithCallCredentials(Credentials{"Anthropic": APIKey("v")}))
	if err == nil {
		t.Fatal("CreateCall accepted an invalid per-Call credential set")
	}
	if result == nil || result.IdempotencyKey == "" {
		t.Fatalf("result = %+v", result)
	}
	if len(headers) != 0 {
		t.Fatal("the invalid per-Call set reached the server")
	}
}

func TestTransportDoesNotRetryAcceptedCallProblems(t *testing.T) {
	tests := []struct {
		name     string
		location string
	}{
		{name: "Location and call_id", location: "/v1/calls/call-1"},
		{name: "call_id only"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var requests atomic.Int32
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if tt.location != "" {
					w.Header().Set("Location", tt.location)
				}
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"type":"`+TypeURI("unavailable")+
					`","title":"Unavailable","status":503,"call_id":"call-1"}`)
			})
			result, err := client.CreateCall(context.Background(), minimalRequest())
			if !errors.Is(err, ErrUnavailable) {
				t.Fatalf("error = %v", err)
			}
			if result == nil || result.IdempotencyKey == "" {
				t.Fatalf("result = %+v", result)
			}
			if requests.Load() != 1 {
				t.Fatalf("requests = %d, want no retry", requests.Load())
			}
		})
	}
}

func TestTransportDoesNotRetryBudgetExceeded(t *testing.T) {
	var requests atomic.Int32
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/problem+json")
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"type":"`+TypeURI("budget_exceeded")+`","title":"Budget","status":429}`)
	})
	_, err := client.CreateCall(context.Background(), minimalRequest())
	if !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("error = %v", err)
	}
	if requests.Load() != 1 {
		t.Fatalf("requests = %d, want no retry", requests.Load())
	}
}

func TestTransportRetriesQueueFull(t *testing.T) {
	var requests atomic.Int32
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			w.Header().Set("Content-Type", "application/problem+json")
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"type":"`+TypeURI("queue_full")+`","title":"Queue","status":429}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, callJSON("succeeded"))
	})
	if _, err := client.CreateCall(context.Background(), minimalRequest()); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 2 {
		t.Fatalf("requests = %d, want one retry", requests.Load())
	}
}

type tlsFailTransport struct {
	calls atomic.Int32
}

func (t *tlsFailTransport) RoundTrip(*http.Request) (*http.Response, error) {
	t.calls.Add(1)
	return nil, &url.Error{Op: "Get", URL: "https://gearbox", Err: x509.UnknownAuthorityError{}}
}

func TestWaitCallReturnsLocalErrorsAtOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	t.Run("response cap", func(t *testing.T) {
		var requests atomic.Int32
		body := strings.Repeat(" ", 64) + callJSON("succeeded")
		client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, body)
		}, WithMaxResponseBytes(32), WithRetries(0))
		_, err := client.WaitCall(ctx, "abc")
		if err == nil || !strings.Contains(err.Error(), "WithMaxResponseBytes") {
			t.Fatalf("error = %v", err)
		}
		if requests.Load() != 1 {
			t.Fatalf("requests = %d", requests.Load())
		}
	})

	t.Run("decode error", func(t *testing.T) {
		var requests atomic.Int32
		client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "not json")
		}, WithRetries(0))
		_, err := client.WaitCall(ctx, "abc")
		if err == nil {
			t.Fatal("WaitCall retried a decode error")
		}
		if requests.Load() != 1 {
			t.Fatalf("requests = %d", requests.Load())
		}
	})

	t.Run("token failure", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Error("the request reached the server")
		}))
		defer server.Close()
		var tokenCalls atomic.Int32
		tokenErr := errors.New("no token")
		client, err := New(server.URL, func(context.Context) (string, error) {
			tokenCalls.Add(1)
			return "", tokenErr
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = client.WaitCall(ctx, "abc")
		if !errors.Is(err, tokenErr) {
			t.Fatalf("error = %v", err)
		}
		if tokenCalls.Load() != 1 {
			t.Fatalf("token source calls = %d", tokenCalls.Load())
		}
	})

	t.Run("3xx", func(t *testing.T) {
		var requests atomic.Int32
		client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.Header().Set("Location", "https://example.invalid/")
			w.WriteHeader(http.StatusFound)
		})
		_, err := client.WaitCall(ctx, "abc")
		var problem *Error
		if !errors.As(err, &problem) || problem.Status != http.StatusFound {
			t.Fatalf("error = %v", err)
		}
		if requests.Load() != 1 {
			t.Fatalf("requests = %d", requests.Load())
		}
	})

	t.Run("TLS", func(t *testing.T) {
		transport := &tlsFailTransport{}
		client := testClient(t, func(http.ResponseWriter, *http.Request) {
			t.Error("the request reached the server")
		}, WithTransport(transport))
		_, err := client.WaitCall(ctx, "abc")
		if err == nil {
			t.Fatal("WaitCall retried a TLS failure")
		}
		if transport.calls.Load() != 1 {
			t.Fatalf("transport calls = %d", transport.calls.Load())
		}
	})
}

type dnsNotFoundTransport struct {
	calls atomic.Int32
}

func (t *dnsNotFoundTransport) RoundTrip(*http.Request) (*http.Response, error) {
	t.calls.Add(1)
	return nil, &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{
		Err: "no such host", Name: "gearbox.invalid", IsNotFound: true,
	}}
}

func TestTransportDoesNotRetryDNSNotFound(t *testing.T) {
	transport := &dnsNotFoundTransport{}
	client := testClient(t, func(http.ResponseWriter, *http.Request) {
		t.Error("the request reached the server")
	}, WithTransport(transport))
	result, err := client.CreateCall(context.Background(), minimalRequest())
	if err == nil {
		t.Fatal("CreateCall retried a DNS not-found")
	}
	var dnsErr *net.DNSError
	if !errors.As(err, &dnsErr) || !dnsErr.IsNotFound {
		t.Fatalf("error = %v", err)
	}
	if result == nil || result.IdempotencyKey == "" {
		t.Fatalf("result = %+v", result)
	}
	if transport.calls.Load() != 1 {
		t.Fatalf("transport calls = %d", transport.calls.Load())
	}
}

type truncatedReader struct {
	data []byte
	err  error
}

func (r *truncatedReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

type truncatedThenOKTransport struct {
	calls atomic.Int32
}

func (t *truncatedThenOKTransport) RoundTrip(*http.Request) (*http.Response, error) {
	n := t.calls.Add(1)
	var body io.ReadCloser
	if n == 1 {
		body = io.NopCloser(&truncatedReader{data: []byte(`{"id":`), err: io.ErrUnexpectedEOF})
	} else {
		body = io.NopCloser(strings.NewReader(callJSON("succeeded")))
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       body,
	}, nil
}

func TestWaitCallRetriesTruncatedBody(t *testing.T) {
	transport := &truncatedThenOKTransport{}
	client := testClient(t, func(http.ResponseWriter, *http.Request) {
		t.Error("the request reached the server")
	}, WithTransport(transport), WithRetries(0))
	call, err := client.WaitCall(context.Background(), "abc")
	if err != nil {
		t.Fatal(err)
	}
	if call.State != CallStateSucceeded {
		t.Fatalf("state = %q", call.State)
	}
	if transport.calls.Load() != 2 {
		t.Fatalf("transport calls = %d", transport.calls.Load())
	}
}

type tlsAlertTransport struct {
	calls atomic.Int32
}

func (t *tlsAlertTransport) RoundTrip(*http.Request) (*http.Response, error) {
	t.calls.Add(1)
	return nil, &net.OpError{Op: "read", Net: "tcp", Err: tls.AlertError(40)}
}

func TestWaitCallDoesNotRetryRemoteTLSAlert(t *testing.T) {
	transport := &tlsAlertTransport{}
	client := testClient(t, func(http.ResponseWriter, *http.Request) {
		t.Error("the request reached the server")
	}, WithTransport(transport))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := client.WaitCall(ctx, "abc")
	if err == nil {
		t.Fatal("WaitCall retried a remote TLS alert")
	}
	if transport.calls.Load() != 1 {
		t.Fatalf("transport calls = %d", transport.calls.Load())
	}
}

func TestTransportDoesNotRetryOversizedAcceptedProblem(t *testing.T) {
	var requests atomic.Int32
	body := `{"type":"` + TypeURI("unavailable") + `","title":"Unavailable","status":503,"call_id":"11111111-1111-4111-8111-111111111111","padding":"` + strings.Repeat("x", 64) + `"}`
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, body)
	}, WithMaxResponseBytes(32))
	result, err := client.CreateCall(context.Background(), minimalRequest())
	if err == nil {
		t.Fatal("CreateCall accepted an oversized problem")
	}
	if !errors.Is(err, errResponseCap) {
		t.Fatalf("error = %v", err)
	}
	if result == nil || result.IdempotencyKey == "" {
		t.Fatalf("result = %+v", result)
	}
	if requests.Load() != 1 {
		t.Fatalf("requests = %d", requests.Load())
	}
}

type readErrorBody struct{ err error }

func (b *readErrorBody) Read([]byte) (int, error) { return 0, b.err }
func (b *readErrorBody) Close() error             { return nil }

type probeErrorTransport struct {
	calls atomic.Int32
	err   error
}

func (t *probeErrorTransport) RoundTrip(*http.Request) (*http.Response, error) {
	t.calls.Add(1)
	return &http.Response{
		StatusCode: http.StatusServiceUnavailable,
		Header:     http.Header{"Content-Type": []string{"application/problem+json"}},
		Body:       &readErrorBody{err: t.err},
	}, nil
}

func TestTransportReturnsProbeReadError(t *testing.T) {
	probeErr := errors.New("probe read failed")
	transport := &probeErrorTransport{err: probeErr}
	client := testClient(t, func(http.ResponseWriter, *http.Request) {
		t.Error("the request reached the server")
	}, WithTransport(transport))
	result, err := client.CreateCall(context.Background(), minimalRequest())
	if !errors.Is(err, probeErr) {
		t.Fatalf("error = %v", err)
	}
	if result == nil || result.IdempotencyKey == "" {
		t.Fatalf("result = %+v", result)
	}
	if transport.calls.Load() != 1 {
		t.Fatalf("transport calls = %d", transport.calls.Load())
	}
}
