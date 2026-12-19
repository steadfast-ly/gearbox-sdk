package gearbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testCallID = "11111111-1111-4111-8111-111111111111"

func streamCallStartJSON(state string) string {
	return fmt.Sprintf(`{"type":"call.start","id":%q,"state":%q,"resolved":{"chain":[],"catalog_revision":"r1","price_revision":"p1"},"flags":[]}`, testCallID, state)
}

func streamCallJSON(event, state string) string {
	return fmt.Sprintf(`{"type":%q,"id":%q,"state":%q,"charge":0,"ambiguous":false,"flags":[],"resolved":{"chain":[],"catalog_revision":"r1","price_revision":"p1"},"attempts":[]}`, event, testCallID, state)
}

func sseFrame(event, id, data string) string {
	if id == "" {
		return fmt.Sprintf("event: %s\ndata: %s\n\n", event, data)
	}
	return fmt.Sprintf("event: %s\nid: %s\ndata: %s\n\n", event, id, data)
}

func writeSSE(w http.ResponseWriter, frames ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	for _, frame := range frames {
		if _, err := io.WriteString(w, frame); err != nil {
			return
		}
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
	}
}

func collectStream(seq iter.Seq2[StreamEvent, error]) ([]StreamEvent, error) {
	var events []StreamEvent
	for event, err := range seq {
		if err != nil {
			return events, err
		}
		events = append(events, event)
	}
	return events, nil
}

func requireStreamError(t *testing.T, err error) *StreamError {
	t.Helper()
	var streamErr *StreamError
	if !errors.As(err, &streamErr) {
		t.Fatalf("error = %T %v, want *StreamError", err, err)
	}
	return streamErr
}

type trackingBody struct {
	io.ReadCloser
	closed atomic.Bool
}

func (b *trackingBody) Close() error {
	b.closed.Store(true)
	return b.ReadCloser.Close()
}

type trackingTransport struct {
	base   http.RoundTripper
	mu     sync.Mutex
	bodies []*trackingBody
}

func (t *trackingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	body := &trackingBody{ReadCloser: resp.Body}
	t.mu.Lock()
	t.bodies = append(t.bodies, body)
	t.mu.Unlock()
	resp.Body = body
	return resp, nil
}

func (t *trackingTransport) last() *trackingBody {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.bodies) == 0 {
		return nil
	}
	return t.bodies[len(t.bodies)-1]
}

func TestStreamEventDecode(t *testing.T) {
	tests := []struct {
		name  string
		event StreamEvent
		check func(*testing.T, any)
	}{
		{
			name:  "call.start",
			event: StreamEvent{Type: "call.start", Data: json.RawMessage(streamCallStartJSON("running"))},
			check: func(t *testing.T, value any) {
				ev, ok := value.(*StreamCallStartEvent)
				if !ok {
					t.Fatalf("Decode() = %T, want *StreamCallStartEvent", value)
				}
				if ev.State != CallStateRunning || ev.Type != StreamCallStartEventTypeCallStart || ev.Id.String() != testCallID {
					t.Fatalf("event = %+v", ev)
				}
			},
		},
		{
			name:  "call.state",
			event: StreamEvent{Type: "call.state", Data: json.RawMessage(`{"type":"call.state","state":"waiting","not_before":"2026-12-19T12:00:00Z"}`)},
			check: func(t *testing.T, value any) {
				ev, ok := value.(*StreamCallStateEvent)
				if !ok {
					t.Fatalf("Decode() = %T, want *StreamCallStateEvent", value)
				}
				if ev.State != CallStateWaiting || ev.NotBefore == nil || ev.Type != StreamCallStateEventTypeCallState {
					t.Fatalf("event = %+v", ev)
				}
			},
		},
		{
			name:  "attempt.start",
			event: StreamEvent{Type: "attempt.start", Data: json.RawMessage(`{"type":"attempt.start","number":2,"purpose":"repair","rung":1,"deployment":"dep-1"}`)},
			check: func(t *testing.T, value any) {
				ev, ok := value.(*StreamAttemptStartEvent)
				if !ok {
					t.Fatalf("Decode() = %T, want *StreamAttemptStartEvent", value)
				}
				if ev.Number != 2 || ev.Purpose != AttemptPurposeRepair || ev.Rung != 1 || ev.Deployment != "dep-1" {
					t.Fatalf("event = %+v", ev)
				}
			},
		},
		{
			name:  "reset",
			event: StreamEvent{Type: "reset", Data: json.RawMessage(`{"type":"reset","attempt":2,"purpose":"repair","rung":1}`)},
			check: func(t *testing.T, value any) {
				ev, ok := value.(*StreamResetEvent)
				if !ok {
					t.Fatalf("Decode() = %T, want *StreamResetEvent", value)
				}
				if ev.Attempt != 2 || ev.Purpose != AttemptPurposeRepair || ev.Rung != 1 {
					t.Fatalf("event = %+v", ev)
				}
			},
		},
		{
			name:  "gap",
			event: StreamEvent{Type: "gap", Data: json.RawMessage(`{"type":"gap","reason":"expired","attempt":1}`)},
			check: func(t *testing.T, value any) {
				ev, ok := value.(*StreamGapEvent)
				if !ok {
					t.Fatalf("Decode() = %T, want *StreamGapEvent", value)
				}
				if ev.Reason != StreamGapEventReasonExpired || ev.Attempt != 1 {
					t.Fatalf("event = %+v", ev)
				}
			},
		},
		{
			name:  "block.start",
			event: StreamEvent{Type: "block.start", Data: json.RawMessage(`{"type":"block.start","index":0,"block":{"type":"tool_use","id":"call-1","name":"lookup"}}`)},
			check: func(t *testing.T, value any) {
				ev, ok := value.(*StreamBlockStartEvent)
				if !ok {
					t.Fatalf("Decode() = %T, want *StreamBlockStartEvent", value)
				}
				if ev.Index != 0 || ev.Block.Type != StreamBlockStartEventBlockTypeToolUse || ev.Block.Name == nil || *ev.Block.Name != "lookup" {
					t.Fatalf("event = %+v", ev)
				}
			},
		},
		{
			name:  "block.delta",
			event: StreamEvent{Type: "block.delta", Data: json.RawMessage(`{"type":"block.delta","index":0,"delta":{"type":"text","text":"hi"}}`)},
			check: func(t *testing.T, value any) {
				ev, ok := value.(*StreamBlockDeltaEvent)
				if !ok {
					t.Fatalf("Decode() = %T, want *StreamBlockDeltaEvent", value)
				}
				if ev.Index != 0 || ev.Delta.Type != StreamBlockDeltaEventDeltaTypeText || ev.Delta.Text == nil || *ev.Delta.Text != "hi" {
					t.Fatalf("event = %+v", ev)
				}
			},
		},
		{
			name:  "block.stop",
			event: StreamEvent{Type: "block.stop", Data: json.RawMessage(`{"type":"block.stop","index":3}`)},
			check: func(t *testing.T, value any) {
				ev, ok := value.(*StreamBlockStopEvent)
				if !ok {
					t.Fatalf("Decode() = %T, want *StreamBlockStopEvent", value)
				}
				if ev.Index != 3 {
					t.Fatalf("event = %+v", ev)
				}
			},
		},
		{
			name:  "call.end",
			event: StreamEvent{Type: "call.end", Data: json.RawMessage(streamCallJSON("call.end", "succeeded"))},
			check: func(t *testing.T, value any) {
				ev, ok := value.(*StreamCallEndEvent)
				if !ok {
					t.Fatalf("Decode() = %T, want *StreamCallEndEvent", value)
				}
				if ev.State != CallStateSucceeded || ev.Type != StreamCallEndEventTypeCallEnd || ev.Id.String() != testCallID {
					t.Fatalf("event = %+v", ev)
				}
			},
		},
		{
			name:  "call.detached",
			event: StreamEvent{Type: "call.detached", Data: json.RawMessage(streamCallJSON("call.detached", "running"))},
			check: func(t *testing.T, value any) {
				ev, ok := value.(*StreamCallDetachedEvent)
				if !ok {
					t.Fatalf("Decode() = %T, want *StreamCallDetachedEvent", value)
				}
				if ev.State != CallStateRunning || ev.Type != StreamCallDetachedEventTypeCallDetached || ev.Id.String() != testCallID {
					t.Fatalf("event = %+v", ev)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.event.Decode()
			if err != nil {
				t.Fatalf("Decode() error = %v", err)
			}
			tt.check(t, got)
		})
	}
}

func TestStreamEventDecodeUnknown(t *testing.T) {
	raw := json.RawMessage(`{"type":"future.event","answer":42}`)
	got, err := StreamEvent{ID: "2.3", Type: "future.event", Data: raw}.Decode()
	if err != nil {
		t.Fatalf("Decode() error = %v", err)
	}
	unknown, ok := got.(StreamEventUnknown)
	if !ok {
		t.Fatalf("Decode() = %T, want StreamEventUnknown", got)
	}
	if unknown.Type != "future.event" {
		t.Fatalf("Type = %q", unknown.Type)
	}
	if !bytes.Equal(unknown.Data, raw) {
		t.Fatalf("Data = %s, want %s", unknown.Data, raw)
	}
}

func TestStreamEventDecodeMalformedKnown(t *testing.T) {
	for _, event := range []StreamEvent{
		{Type: "block.delta", Data: json.RawMessage(`{"type":"block.delta","index":"not-an-int"}`)},
		{Type: "call.start", Data: json.RawMessage(`{`)},
	} {
		got, err := event.Decode()
		if err == nil || got != nil {
			t.Fatalf("Decode(%s) = %v, %v; want nil, error", event.Type, got, err)
		}
	}
}

func TestStreamCallStreamsEvents(t *testing.T) {
	var (
		mu       sync.Mutex
		method   string
		path     string
		headers  http.Header
		body     []byte
		requests atomic.Int32
	)
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		method = r.Method
		path = r.URL.Path
		headers = r.Header.Clone()
		body = raw
		mu.Unlock()
		writeSSE(w,
			sseFrame("call.start", "0.0", streamCallStartJSON("running")),
			sseFrame("attempt.start", "1.0", `{"type":"attempt.start","number":1,"purpose":"initial","rung":0,"deployment":"dep-1"}`),
			sseFrame("block.start", "1.1", `{"type":"block.start","index":0,"block":{"type":"text"}}`),
			sseFrame("block.delta", "1.2", `{"type":"block.delta","index":0,"delta":{"type":"text","text":"hi"}}`),
			sseFrame("future.event", "1.3", `{"type":"future.event","value":"kept"}`),
			sseFrame("call.end", "", streamCallJSON("call.end", "succeeded")),
			sseFrame("block.stop", "1.4", `{"type":"block.stop","index":0}`),
		)
	})

	req := minimalRequest()
	events, err := collectStream(client.StreamCall(context.Background(), req, WithIdempotencyKey("key-1")))
	if err != nil {
		t.Fatalf("StreamCall() error = %v", err)
	}
	if len(events) != 6 {
		t.Fatalf("got %d events, want 6: %+v", len(events), events)
	}
	if req.Delivery != nil {
		t.Fatalf("StreamCall mutated req.Delivery = %v", *req.Delivery)
	}
	if got := events[0]; got.ID != "0.0" || got.Type != "call.start" {
		t.Fatalf("first event = %+v", got)
	}
	if got := events[4]; got.ID != "1.3" || got.Type != "future.event" {
		t.Fatalf("unknown event = %+v", got)
	}
	decoded, err := events[4].Decode()
	if err != nil {
		t.Fatalf("Decode unknown error = %v", err)
	}
	if unknown, ok := decoded.(StreamEventUnknown); !ok || unknown.Type != "future.event" {
		t.Fatalf("Decode unknown = %#v", decoded)
	}
	if got := events[5]; got.ID != "" || got.Type != "call.end" {
		t.Fatalf("terminal event = %+v", got)
	}
	end, err := events[5].Decode()
	if err != nil {
		t.Fatalf("Decode call.end error = %v", err)
	}
	if endEvent, ok := end.(*StreamCallEndEvent); !ok || endEvent.State != CallStateSucceeded {
		t.Fatalf("call.end = %#v", end)
	}

	mu.Lock()
	defer mu.Unlock()
	if method != http.MethodPost || path != "/v1/calls" {
		t.Fatalf("request = %s %s", method, path)
	}
	if got := headers.Get("Accept"); got != "text/event-stream" {
		t.Fatalf("Accept = %q", got)
	}
	if got := headers.Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q", got)
	}
	if got := headers.Get("Idempotency-Key"); got != "key-1" {
		t.Fatalf("Idempotency-Key = %q", got)
	}
	if got := headers.Get("Authorization"); got != "Bearer test-token" {
		t.Fatalf("Authorization = %q", got)
	}
	if got := headers.Get("User-Agent"); got != defaultUserAgent {
		t.Fatalf("User-Agent = %q", got)
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("request body = %s: %v", body, err)
	}
	if payload["delivery"] != "stream" {
		t.Fatalf("request delivery = %v", payload["delivery"])
	}
	if requests.Load() != 1 {
		t.Fatalf("requests = %d", requests.Load())
	}
}

func TestStreamCallLazyAndSingleUse(t *testing.T) {
	var (
		mu       sync.Mutex
		key      string
		requests atomic.Int32
	)
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		mu.Lock()
		key = r.Header.Get("Idempotency-Key")
		mu.Unlock()
		writeSSE(w, sseFrame("call.start", "0.0", streamCallStartJSON("running")), sseFrame("call.end", "", streamCallJSON("call.end", "succeeded")))
	})

	seq := client.StreamCall(context.Background(), minimalRequest())
	if requests.Load() != 0 {
		t.Fatalf("request sent before range: %d", requests.Load())
	}
	events, err := collectStream(seq)
	if err != nil {
		t.Fatalf("first range error = %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("events = %+v", events)
	}
	if requests.Load() != 1 {
		t.Fatalf("requests after range = %d", requests.Load())
	}
	mu.Lock()
	sentKey := key
	mu.Unlock()
	if sentKey == "" {
		t.Fatal("Idempotency-Key was empty")
	}

	var (
		secondErr   error
		secondEvent StreamEvent
		iterations  int
	)
	for event, err := range seq {
		iterations++
		secondEvent = event
		secondErr = err
	}
	if iterations != 1 {
		t.Fatalf("second range yielded %d items", iterations)
	}
	if secondEvent.ID != "" || secondEvent.Type != "" || len(secondEvent.Data) != 0 {
		t.Fatalf("second range event = %+v", secondEvent)
	}
	if !errors.Is(secondErr, ErrStreamUsed) {
		t.Fatalf("second range error = %v, want ErrStreamUsed", secondErr)
	}
	streamErr := requireStreamError(t, secondErr)
	if streamErr.IdempotencyKey != sentKey {
		t.Fatalf("StreamError.IdempotencyKey = %q, want %q", streamErr.IdempotencyKey, sentKey)
	}
	if requests.Load() != 1 {
		t.Fatalf("second range sent a request: %d", requests.Load())
	}
}

func TestStreamCallBreakClosesBody(t *testing.T) {
	transport := &trackingTransport{base: http.DefaultTransport}
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		writeSSE(w, sseFrame("call.start", "0.0", streamCallStartJSON("running")))
		select {
		case <-r.Context().Done():
		case <-time.After(500 * time.Millisecond):
		}
	}, WithTransport(transport))

	for event, err := range client.StreamCall(context.Background(), minimalRequest(), WithIdempotencyKey("break-key")) {
		if err != nil {
			t.Fatalf("StreamCall() error = %v", err)
		}
		if event.Type != "call.start" {
			t.Fatalf("event = %+v", event)
		}
		break
	}
	body := transport.last()
	if body == nil {
		t.Fatal("transport saw no response")
	}
	if !body.closed.Load() {
		t.Fatal("break did not close the response body")
	}
}

func TestStreamCallParsesSSE(t *testing.T) {
	t.Run("comments are skipped", func(t *testing.T) {
		client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			writeSSE(w,
				": ping\n\n",
				sseFrame("call.start", "0.0", streamCallStartJSON("running")),
				": ping\n\n",
				sseFrame("call.end", "", streamCallJSON("call.end", "succeeded")),
				": ping\n\n",
			)
		})
		events, err := collectStream(client.StreamCall(context.Background(), minimalRequest()))
		if err != nil {
			t.Fatalf("StreamCall() error = %v", err)
		}
		if len(events) != 2 || events[0].Type != "call.start" || events[1].Type != "call.end" {
			t.Fatalf("events = %+v", events)
		}
	})

	t.Run("multi-line data", func(t *testing.T) {
		client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			writeSSE(w,
				"event: call.start\nid: 0.0\ndata: "+streamCallStartJSON("running")+"\n\n",
				"event: call.state\ndata: {\"type\":\"call.state\",\ndata: \"state\":\"waiting\",\ndata: \"not_before\":\"2026-12-19T12:00:00Z\"}\n\n",
				sseFrame("call.end", "", streamCallJSON("call.end", "succeeded")),
			)
		})
		events, err := collectStream(client.StreamCall(context.Background(), minimalRequest()))
		if err != nil {
			t.Fatalf("StreamCall() error = %v", err)
		}
		if len(events) != 3 {
			t.Fatalf("events = %+v", events)
		}
		if !strings.Contains(string(events[1].Data), "\n") {
			t.Fatalf("multi-line data = %q", events[1].Data)
		}
		decoded, err := events[1].Decode()
		if err != nil {
			t.Fatalf("Decode() error = %v", err)
		}
		stateEvent, ok := decoded.(*StreamCallStateEvent)
		if !ok || stateEvent.State != CallStateWaiting || stateEvent.NotBefore == nil {
			t.Fatalf("call.state = %#v", decoded)
		}
	})

	t.Run("leading BOM is stripped", func(t *testing.T) {
		client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			writeSSE(w,
				"\xef\xbb\xbfevent: future.event\ndata: {\"answer\":42}\n\n",
				sseFrame("call.end", "", streamCallJSON("call.end", "succeeded")),
			)
		})
		events, err := collectStream(client.StreamCall(context.Background(), minimalRequest()))
		if err != nil {
			t.Fatalf("StreamCall() error = %v", err)
		}
		if len(events) != 2 || events[0].Type != "future.event" {
			t.Fatalf("events = %+v", events)
		}
		decoded, err := events[0].Decode()
		if err != nil {
			t.Fatalf("Decode() error = %v", err)
		}
		unknown, ok := decoded.(StreamEventUnknown)
		if !ok || unknown.Type != "future.event" {
			t.Fatalf("Decode() = %#v, want StreamEventUnknown future.event", decoded)
		}
	})

	t.Run("SSE event name wins over data type", func(t *testing.T) {
		client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			writeSSE(w,
				sseFrame("x", "1.0", streamCallJSON("call.end", "succeeded")),
				sseFrame("call.end", "", streamCallJSON("call.end", "succeeded")),
			)
		})
		events, err := collectStream(client.StreamCall(context.Background(), minimalRequest()))
		if err != nil {
			t.Fatalf("StreamCall() error = %v", err)
		}
		if len(events) != 2 {
			t.Fatalf("events = %+v", events)
		}
		if events[0].Type != "x" {
			t.Fatalf("first event type = %q, want x", events[0].Type)
		}
		decoded, err := events[0].Decode()
		if err != nil {
			t.Fatalf("Decode() error = %v", err)
		}
		unknown, ok := decoded.(StreamEventUnknown)
		if !ok || unknown.Type != "x" {
			t.Fatalf("Decode() = %#v, want StreamEventUnknown x", decoded)
		}
		if events[1].Type != "call.end" {
			t.Fatalf("second event = %+v, want call.end", events[1])
		}
	})

	t.Run("CRLF line endings", func(t *testing.T) {
		client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: call.start\r\nid: 0.0\r\ndata: "+streamCallStartJSON("running")+"\r\n\r\n")
			_, _ = io.WriteString(w, "event: call.end\r\ndata: "+streamCallJSON("call.end", "succeeded")+"\r\n\r\n")
		})
		events, err := collectStream(client.StreamCall(context.Background(), minimalRequest()))
		if err != nil {
			t.Fatalf("StreamCall() error = %v", err)
		}
		if len(events) != 2 {
			t.Fatalf("events = %+v", events)
		}
		if events[0].ID != "0.0" || events[0].Type != "call.start" {
			t.Fatalf("first event = %+v", events[0])
		}
		if _, err := events[0].Decode(); err != nil {
			t.Fatalf("Decode() error = %v", err)
		}
	})
}

func TestStreamCallIdleTimeout(t *testing.T) {
	t.Run("expires", func(t *testing.T) {
		client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			writeSSE(w, sseFrame("call.start", "0.0", streamCallStartJSON("running")))
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		}, WithStreamIdleTimeout(50*time.Millisecond))

		events, err := collectStream(client.StreamCall(context.Background(), minimalRequest(), WithIdempotencyKey("idle-key")))
		if len(events) != 1 {
			t.Fatalf("events = %+v", events)
		}
		if !errors.Is(err, ErrStreamInterrupted) {
			t.Fatalf("error = %v, want ErrStreamInterrupted", err)
		}
		streamErr := requireStreamError(t, err)
		if streamErr.IdempotencyKey != "idle-key" || streamErr.CallID != testCallID || streamErr.Cursor != "0.0" {
			t.Fatalf("StreamError = %+v", streamErr)
		}
	})

	t.Run("expires before response headers", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			call func(*Client) iter.Seq2[StreamEvent, error]
		}{
			{
				name: "StreamCall",
				call: func(c *Client) iter.Seq2[StreamEvent, error] {
					return c.StreamCall(context.Background(), minimalRequest(), WithIdempotencyKey("header-key"))
				},
			},
			{
				name: "AttachStream",
				call: func(c *Client) iter.Seq2[StreamEvent, error] {
					return c.AttachStream(context.Background(), testCallID, "1.0")
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				block := make(chan struct{})
				client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
					select {
					case <-r.Context().Done():
					case <-block:
					}
				}, WithStreamIdleTimeout(50*time.Millisecond))
				t.Cleanup(func() { close(block) })

				type result struct {
					events []StreamEvent
					err    error
				}
				done := make(chan result, 1)
				go func() {
					events, err := collectStream(tc.call(client))
					done <- result{events: events, err: err}
				}()
				var got result
				select {
				case got = <-done:
				case <-time.After(time.Second):
					t.Fatalf("%s did not end before response headers within the idle bound", tc.name)
				}
				events, err := got.events, got.err
				if len(events) != 0 {
					t.Fatalf("events = %+v", events)
				}
				if !errors.Is(err, ErrStreamInterrupted) {
					t.Fatalf("error = %v, want ErrStreamInterrupted", err)
				}
				streamErr := requireStreamError(t, err)
				if tc.name == "StreamCall" && (streamErr.IdempotencyKey != "header-key" || streamErr.CallID != "") {
					t.Fatalf("StreamError = %+v", streamErr)
				}
				if tc.name == "AttachStream" && (streamErr.CallID != testCallID || streamErr.Cursor != "1.0") {
					t.Fatalf("StreamError = %+v", streamErr)
				}
			})
		}
	})

	t.Run("slow request upload does not consume header idle", func(t *testing.T) {
		text := strings.Repeat("a", 32<<20)
		req := &CallRequest{
			Model: Alias("claude"),
			Messages: []Message{{
				Role:    MessageRoleUser,
				Content: []ContentBlock{{Type: ContentBlockTypeText, Text: &text}},
			}},
		}
		client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			slow := make([]byte, 64<<10)
			for range 10 {
				if _, err := io.ReadFull(r.Body, slow); err != nil {
					return
				}
				time.Sleep(50 * time.Millisecond)
			}
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				return
			}
			writeSSE(w,
				sseFrame("call.start", "0.0", streamCallStartJSON("running")),
				sseFrame("call.end", "", streamCallJSON("call.end", "succeeded")),
			)
		}, WithStreamIdleTimeout(100*time.Millisecond))

		events, err := collectStream(client.StreamCall(context.Background(), req))
		if err != nil {
			t.Fatalf("StreamCall() error = %v, want nil after slow upload", err)
		}
		if len(events) != 2 {
			t.Fatalf("events = %+v, want 2", events)
		}
	})
	t.Run("retried request re-arms header idle", func(t *testing.T) {
		const (
			idle          = 400 * time.Millisecond
			retryDial     = 250 * time.Millisecond
			responseDelay = 250 * time.Millisecond
		)
		var streamAttempts atomic.Int32
		var dials atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/calls" {
				_, _ = io.WriteString(w, "ok")
				return
			}
			if streamAttempts.Add(1) == 1 {
				_, _ = io.Copy(io.Discard, r.Body)
				hijacker, ok := w.(http.Hijacker)
				if !ok {
					t.Error("server does not support hijacking")
					return
				}
				conn, _, err := hijacker.Hijack()
				if err != nil {
					t.Errorf("Hijack() error = %v", err)
					return
				}
				_ = conn.Close()
				return
			}
			time.Sleep(responseDelay)
			writeSSE(w,
				sseFrame("call.start", "0.0", streamCallStartJSON("running")),
				sseFrame("call.end", "", streamCallJSON("call.end", "succeeded")),
			)
		}))
		t.Cleanup(server.Close)
		transport := &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				if dials.Add(1) > 1 {
					select {
					case <-time.After(retryDial):
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				var dialer net.Dialer
				return dialer.DialContext(ctx, network, addr)
			},
		}
		t.Cleanup(transport.CloseIdleConnections)

		putIdle := make(chan error, 1)
		warmupCtx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
			PutIdleConn: func(err error) { putIdle <- err },
		})
		warmupReq, err := http.NewRequestWithContext(warmupCtx, http.MethodGet, server.URL+"/warmup", nil)
		if err != nil {
			t.Fatal(err)
		}
		warmupResp, err := (&http.Client{Transport: transport}).Do(warmupReq)
		if err != nil {
			t.Fatalf("warmup request error = %v", err)
		}
		_, _ = io.Copy(io.Discard, warmupResp.Body)
		_ = warmupResp.Body.Close()
		if err := <-putIdle; err != nil {
			t.Fatalf("warmup connection not idle: %v", err)
		}

		client, err := New(server.URL, StaticToken("test-token"), WithTransport(transport), WithStreamIdleTimeout(idle))
		if err != nil {
			t.Fatal(err)
		}
		events, err := collectStream(client.StreamCall(context.Background(), minimalRequest(), WithIdempotencyKey("retry-key")))
		if err != nil {
			t.Fatalf("StreamCall() error = %v, want nil after transport retry", err)
		}
		if attempts := streamAttempts.Load(); attempts != 2 {
			t.Fatalf("stream attempts = %d, want 2 (transport retry)", attempts)
		}
		if len(events) != 2 || events[0].Type != "call.start" || events[1].Type != "call.end" {
			t.Fatalf("events = %+v", events)
		}
	})

	t.Run("context wins before response headers", func(t *testing.T) {
		block := make(chan struct{})
		client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-block:
			}
		}, WithStreamIdleTimeout(500*time.Millisecond))
		t.Cleanup(func() { close(block) })

		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_, err := collectStream(client.StreamCall(ctx, minimalRequest()))
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want context.DeadlineExceeded", err)
		}
		if errors.Is(err, ErrStreamInterrupted) {
			t.Fatalf("error = %v, context cancellation must not report ErrStreamInterrupted", err)
		}
	})

	t.Run("ping resets the timer", func(t *testing.T) {
		client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			write := func(frame string) {
				_, _ = io.WriteString(w, frame)
				if flusher != nil {
					flusher.Flush()
				}
			}
			write(sseFrame("call.start", "0.0", streamCallStartJSON("running")))
			for range 2 {
				time.Sleep(200 * time.Millisecond)
				write(": ping\n\n")
			}
			time.Sleep(200 * time.Millisecond)
			write(sseFrame("call.end", "", streamCallJSON("call.end", "succeeded")))
		}, WithStreamIdleTimeout(350*time.Millisecond))

		events, err := collectStream(client.StreamCall(context.Background(), minimalRequest()))
		if err != nil {
			t.Fatalf("StreamCall() error = %v", err)
		}
		if len(events) != 2 || events[1].Type != "call.end" {
			t.Fatalf("events = %+v", events)
		}
	})

	t.Run("slow consumer body does not trip the timer", func(t *testing.T) {
		const idle = 50 * time.Millisecond
		inBody := make(chan struct{})
		serverSent := make(chan struct{})
		client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			write := func(frame string) {
				_, _ = io.WriteString(w, frame)
				if flusher != nil {
					flusher.Flush()
				}
			}
			write(sseFrame("call.start", "0.0", streamCallStartJSON("running")))
			select {
			case <-inBody:
			case <-r.Context().Done():
				return
			}
			write(sseFrame("call.end", "", streamCallJSON("call.end", "succeeded")))
			close(serverSent)
		}, WithStreamIdleTimeout(idle))

		var events []StreamEvent
		var streamErr error
		for ev, err := range client.StreamCall(context.Background(), minimalRequest()) {
			if err != nil {
				streamErr = err
				break
			}
			events = append(events, ev)
			if ev.Type == "call.start" {
				close(inBody)
				<-serverSent
				time.Sleep(3 * idle)
			}
		}
		if streamErr != nil {
			t.Fatalf("StreamCall() error = %v", streamErr)
		}
		if len(events) != 2 || events[1].Type != "call.end" {
			t.Fatalf("events = %+v", events)
		}
	})
}

func TestStreamCallProblemError(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, fmt.Sprintf(`{"type":%q,"title":"Request invalid","status":400,"detail":"bad"}`, TypeURI("request_invalid")))
	})
	_, err := collectStream(client.StreamCall(context.Background(), minimalRequest(), WithIdempotencyKey("bad-key")))
	if !errors.Is(err, ErrRequestInvalid) {
		t.Fatalf("error = %v, want ErrRequestInvalid", err)
	}
	streamErr := requireStreamError(t, err)
	if streamErr.IdempotencyKey != "bad-key" || streamErr.CallID != "" || streamErr.Cursor != "" {
		t.Fatalf("StreamError = %+v", streamErr)
	}
	var problem *Error
	if !errors.As(err, &problem) || problem.Status != http.StatusBadRequest {
		t.Fatalf("problem = %#v", problem)
	}
}

func TestStreamCallUnavailableKeepsCallIDAndLocation(t *testing.T) {
	location := "/v1/calls/" + testCallID
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.Header().Set("Location", location)
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, fmt.Sprintf(`{"type":%q,"title":"Unavailable","status":503,"call_id":%q}`, TypeURI("unavailable"), testCallID))
	})
	_, err := collectStream(client.StreamCall(context.Background(), minimalRequest(), WithIdempotencyKey("unavailable-key")))
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("error = %v, want ErrUnavailable", err)
	}
	streamErr := requireStreamError(t, err)
	if streamErr.IdempotencyKey != "unavailable-key" || streamErr.CallID != testCallID || streamErr.Cursor != "" {
		t.Fatalf("StreamError = %+v", streamErr)
	}
	var problem *Error
	if !errors.As(err, &problem) {
		t.Fatalf("error = %v, want *Error", err)
	}
	if problem.Status != http.StatusServiceUnavailable || problem.CallID != testCallID || problem.Location != location || problem.RetryAfter != time.Second {
		t.Fatalf("problem = %+v", problem)
	}
}

func TestStreamCallEOFFailureAndDetach(t *testing.T) {
	t.Run("EOF before terminal", func(t *testing.T) {
		client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			writeSSE(w, sseFrame("call.start", "0.0", streamCallStartJSON("running")))
		})
		events, err := collectStream(client.StreamCall(context.Background(), minimalRequest(), WithIdempotencyKey("eof-key")))
		if len(events) != 1 {
			t.Fatalf("events = %+v", events)
		}
		if !errors.Is(err, ErrStreamInterrupted) {
			t.Fatalf("error = %v, want ErrStreamInterrupted", err)
		}
		streamErr := requireStreamError(t, err)
		if streamErr.IdempotencyKey != "eof-key" || streamErr.CallID != testCallID || streamErr.Cursor != "0.0" {
			t.Fatalf("StreamError = %+v", streamErr)
		}
	})

	t.Run("call.detached ends cleanly", func(t *testing.T) {
		client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			writeSSE(w,
				sseFrame("call.start", "0.0", streamCallStartJSON("running")),
				sseFrame("call.detached", "", streamCallJSON("call.detached", "running")),
			)
		})
		events, err := collectStream(client.StreamCall(context.Background(), minimalRequest()))
		if err != nil {
			t.Fatalf("StreamCall() error = %v", err)
		}
		if len(events) != 2 || events[1].Type != "call.detached" {
			t.Fatalf("events = %+v", events)
		}
	})
}

func TestStreamCallEventTooLarge(t *testing.T) {
	big := strings.Repeat("x", 600)
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		writeSSE(w,
			sseFrame("call.start", "0.0", streamCallStartJSON("running")),
			sseFrame("block.delta", "1.1", fmt.Sprintf(`{"type":"block.delta","index":0,"delta":{"type":"text","text":%q}}`, big)),
		)
	}, WithMaxResponseBytes(256))

	events, err := collectStream(client.StreamCall(context.Background(), minimalRequest(), WithIdempotencyKey("cap-key")))
	if len(events) != 1 || events[0].Type != "call.start" {
		t.Fatalf("events = %+v", events)
	}
	if !errors.Is(err, ErrStreamEventTooLarge) {
		t.Fatalf("error = %v, want ErrStreamEventTooLarge", err)
	}
	streamErr := requireStreamError(t, err)
	if streamErr.IdempotencyKey != "cap-key" || streamErr.CallID != testCallID || streamErr.Cursor != "0.0" {
		t.Fatalf("StreamError = %+v", streamErr)
	}
}

func TestStreamCallCtxCancelClosesWithoutDelete(t *testing.T) {
	var (
		mu      sync.Mutex
		methods []string
	)
	transport := &trackingTransport{base: http.DefaultTransport}
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		methods = append(methods, r.Method)
		mu.Unlock()
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusOK)
			return
		}
		writeSSE(w, sseFrame("call.start", "0.0", streamCallStartJSON("running")))
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}, WithTransport(transport))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var (
		events []StreamEvent
		gotErr error
	)
	for event, err := range client.StreamCall(ctx, minimalRequest(), WithIdempotencyKey("cancel-key")) {
		if err != nil {
			gotErr = err
			break
		}
		events = append(events, event)
		cancel()
	}
	if len(events) != 1 {
		t.Fatalf("events = %+v", events)
	}
	if !errors.Is(gotErr, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", gotErr)
	}
	streamErr := requireStreamError(t, gotErr)
	if streamErr.IdempotencyKey != "cancel-key" || streamErr.CallID != testCallID || streamErr.Cursor != "0.0" {
		t.Fatalf("StreamError = %+v", streamErr)
	}
	mu.Lock()
	gotMethods := slices.Clone(methods)
	mu.Unlock()
	if !slices.Equal(gotMethods, []string{http.MethodPost}) {
		t.Fatalf("requests = %v, want only POST", gotMethods)
	}
	body := transport.last()
	if body == nil || !body.closed.Load() {
		t.Fatal("context cancel did not close the response body")
	}
}

func TestStreamCallSetupErrors(t *testing.T) {
	t.Run("nil request", func(t *testing.T) {
		client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		})
		events, err := collectStream(client.StreamCall(context.Background(), nil))
		if len(events) != 0 || err == nil {
			t.Fatalf("events = %+v, err = %v", events, err)
		}
		streamErr := requireStreamError(t, err)
		if streamErr.IdempotencyKey != "" || streamErr.CallID != "" || streamErr.Cursor != "" {
			t.Fatalf("StreamError = %+v", streamErr)
		}
	})

	t.Run("invalid credentials", func(t *testing.T) {
		var requests atomic.Int32
		client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
		})
		_, err := collectStream(client.StreamCall(context.Background(), minimalRequest(),
			WithIdempotencyKey("cred-key"),
			WithCallCredentials(Credentials{"anthropic": Credential{}}),
		))
		if err == nil || !strings.Contains(err.Error(), "empty credential") {
			t.Fatalf("error = %v", err)
		}
		streamErr := requireStreamError(t, err)
		if streamErr.IdempotencyKey != "cred-key" || streamErr.CallID != "" || streamErr.Cursor != "" {
			t.Fatalf("StreamError = %+v", streamErr)
		}
		if requests.Load() != 0 {
			t.Fatalf("requests = %d", requests.Load())
		}
	})

	t.Run("token source error", func(t *testing.T) {
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
		}))
		t.Cleanup(server.Close)
		tokenErr := errors.New("token unavailable")
		client, err := New(server.URL, func(context.Context) (string, error) {
			return "", tokenErr
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = collectStream(client.StreamCall(context.Background(), minimalRequest(), WithIdempotencyKey("token-key")))
		if !errors.Is(err, tokenErr) {
			t.Fatalf("error = %v, want token source error", err)
		}
		streamErr := requireStreamError(t, err)
		if streamErr.IdempotencyKey != "token-key" || streamErr.CallID != "" || streamErr.Cursor != "" {
			t.Fatalf("StreamError = %+v", streamErr)
		}
		if requests.Load() != 0 {
			t.Fatalf("requests = %d", requests.Load())
		}
	})
}

func TestStreamCallCredentialPrecedence(t *testing.T) {
	var (
		mu    sync.Mutex
		calls []string
	)
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		mode := "json"
		if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
			mode = "stream"
		}
		mu.Lock()
		calls = append(calls, mode+":"+r.Header.Get("Gearbox-Credentials"))
		mu.Unlock()
		if mode == "stream" {
			writeSSE(w,
				sseFrame("call.start", "0.0", streamCallStartJSON("running")),
				sseFrame("call.end", "", streamCallJSON("call.end", "succeeded")),
			)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, callJSON("succeeded"))
	}, WithCredentials(Credentials{"anthropic": APIKey("client-key")}))

	callCreds := Credentials{"anthropic": APIKey("call-key")}
	if _, err := client.CreateCall(context.Background(), minimalRequest()); err != nil {
		t.Fatal(err)
	}
	if _, err := collectStream(client.StreamCall(context.Background(), minimalRequest())); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CreateCall(context.Background(), minimalRequest(), WithCallCredentials(callCreds)); err != nil {
		t.Fatal(err)
	}
	if _, err := collectStream(client.StreamCall(context.Background(), minimalRequest(), WithCallCredentials(callCreds))); err != nil {
		t.Fatal(err)
	}

	want := []string{
		`json:anthropic="client-key";type="api-key"`,
		`stream:anthropic="client-key";type="api-key"`,
		`json:anthropic="call-key";type="api-key"`,
		`stream:anthropic="call-key";type="api-key"`,
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(calls, want) {
		t.Fatalf("credential headers = %v, want %v", calls, want)
	}
}

func TestJSONMethodsRefuseStreamDelivery(t *testing.T) {
	var (
		requests atomic.Int32
		tokens   atomic.Int32
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, callJSON("succeeded"))
	}))
	t.Cleanup(server.Close)
	client, err := New(server.URL, func(context.Context) (string, error) {
		tokens.Add(1)
		return "test-token", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	delivery := CallRequestDeliveryStream
	req := minimalRequest()
	req.Delivery = &delivery
	req.OutputSchema = &map[string]interface{}{"bad": make(chan int)}

	result, err := client.CreateCall(context.Background(), req, WithIdempotencyKey("refused"))
	if !errors.Is(err, ErrStreamDelivery) {
		t.Fatalf("CreateCall error = %v, want ErrStreamDelivery", err)
	}
	if result != nil {
		t.Fatalf("CreateCall result = %+v, want nil", result)
	}
	runResult, err := client.Run(context.Background(), req)
	if !errors.Is(err, ErrStreamDelivery) {
		t.Fatalf("Run error = %v, want ErrStreamDelivery", err)
	}
	if runResult != nil {
		t.Fatalf("Run result = %+v, want nil", runResult)
	}
	if requests.Load() != 0 {
		t.Fatalf("requests = %d", requests.Load())
	}
	if tokens.Load() != 0 {
		t.Fatalf("token source calls = %d", tokens.Load())
	}
}

func TestAttachStreamResumesFromCursor(t *testing.T) {
	var (
		mu       sync.Mutex
		method   string
		path     string
		headers  http.Header
		requests atomic.Int32
	)
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		mu.Lock()
		method = r.Method
		path = r.URL.Path
		headers = r.Header.Clone()
		mu.Unlock()
		writeSSE(w,
			sseFrame("call.start", "", streamCallStartJSON("running")),
			sseFrame("call.state", "", `{"type":"call.state","state":"running"}`),
			sseFrame("attempt.start", "4.0", `{"type":"attempt.start","number":4,"purpose":"initial","rung":0,"deployment":"dep-1"}`),
			sseFrame("gap", "", `{"type":"gap","reason":"expired","attempt":4}`),
			sseFrame("block.start", "4.1", `{"type":"block.start","index":0,"block":{"type":"text"}}`),
			sseFrame("block.delta", "4.2", `{"type":"block.delta","index":0,"delta":{"type":"text","text":"hi"}}`),
			sseFrame("block.stop", "", `{"type":"block.stop","index":0}`),
		)
	})

	seq := client.AttachStream(context.Background(), testCallID, "3.2")
	if requests.Load() != 0 {
		t.Fatalf("request sent before range: %d", requests.Load())
	}
	events, err := collectStream(seq)
	if len(events) != 7 {
		t.Fatalf("events = %+v", events)
	}
	if !errors.Is(err, ErrStreamInterrupted) {
		t.Fatalf("error = %v, want ErrStreamInterrupted", err)
	}
	streamErr := requireStreamError(t, err)
	if streamErr.CallID != testCallID || streamErr.Cursor != "4.2" || streamErr.IdempotencyKey != "" {
		t.Fatalf("StreamError = %+v", streamErr)
	}

	mu.Lock()
	if method != http.MethodGet || path != "/v1/calls/"+testCallID+"/events" {
		t.Fatalf("request = %s %s", method, path)
	}
	if got := headers.Get("Last-Event-ID"); got != "3.2" {
		t.Fatalf("Last-Event-ID = %q", got)
	}
	if got := headers.Get("Accept"); got != "text/event-stream" {
		t.Fatalf("Accept = %q", got)
	}
	if got := headers.Get("Authorization"); got != "Bearer test-token" {
		t.Fatalf("Authorization = %q", got)
	}
	if got := headers.Get("Idempotency-Key"); got != "" {
		t.Fatalf("Idempotency-Key = %q", got)
	}
	mu.Unlock()

	var secondErr error
	for _, err := range seq {
		secondErr = err
	}
	if !errors.Is(secondErr, ErrStreamUsed) {
		t.Fatalf("second range error = %v, want ErrStreamUsed", secondErr)
	}
	reused := requireStreamError(t, secondErr)
	if reused.CallID != testCallID || reused.Cursor != "3.2" {
		t.Fatalf("StreamError = %+v", reused)
	}
	if requests.Load() != 1 {
		t.Fatalf("requests = %d", requests.Load())
	}
}

func TestAttachStreamWithoutCursor(t *testing.T) {
	var headers http.Header
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		headers = r.Header.Clone()
		writeSSE(w,
			sseFrame("call.start", "", streamCallStartJSON("running")),
			sseFrame("call.end", "", streamCallJSON("call.end", "succeeded")),
		)
	})
	events, err := collectStream(client.AttachStream(context.Background(), testCallID, ""))
	if err != nil {
		t.Fatalf("AttachStream() error = %v", err)
	}
	if len(events) != 2 || events[1].Type != "call.end" {
		t.Fatalf("events = %+v", events)
	}
	if got := headers.Get("Last-Event-ID"); got != "" {
		t.Fatalf("Last-Event-ID = %q, want absent", got)
	}
}

func TestAttachStreamRateLimited(t *testing.T) {
	var requests atomic.Int32
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/problem+json")
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, fmt.Sprintf(`{"type":%q,"title":"Rate limited","status":429}`, TypeURI("rate_limited")))
	})
	_, err := collectStream(client.AttachStream(context.Background(), testCallID, "5.1"))
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("error = %v, want ErrRateLimited", err)
	}
	streamErr := requireStreamError(t, err)
	if streamErr.CallID != testCallID || streamErr.Cursor != "5.1" || streamErr.IdempotencyKey != "" {
		t.Fatalf("StreamError = %+v", streamErr)
	}
	var problem *Error
	if !errors.As(err, &problem) || problem.RetryAfter != 7*time.Second {
		t.Fatalf("problem = %#v", problem)
	}
	if requests.Load() != 1 {
		t.Fatalf("requests = %d, want 1 (no retry)", requests.Load())
	}
}

func TestAttachStreamEOFKeepsSuppliedCursor(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		writeSSE(w, sseFrame("call.start", "", streamCallStartJSON("running")))
	})
	_, err := collectStream(client.AttachStream(context.Background(), testCallID, "3.2"))
	if !errors.Is(err, ErrStreamInterrupted) {
		t.Fatalf("error = %v, want ErrStreamInterrupted", err)
	}
	streamErr := requireStreamError(t, err)
	if streamErr.CallID != testCallID || streamErr.Cursor != "3.2" || streamErr.IdempotencyKey != "" {
		t.Fatalf("StreamError = %+v", streamErr)
	}
}
