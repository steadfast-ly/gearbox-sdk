package gearbox

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
	"time"
)

// StreamEvent is one Server-Sent Events frame from a Call stream. ID is empty
// on unnumbered frames.
type StreamEvent struct {
	ID   string
	Type string
	Data json.RawMessage
}

// StreamEventUnknown is an event whose type this client does not know.
type StreamEventUnknown struct {
	Type string
	Data json.RawMessage
}

// Decode returns a pointer to the generated branch type for a known event type
// and StreamEventUnknown for any other type.
func (e StreamEvent) Decode() (any, error) {
	switch e.Type {
	case "call.start":
		return decodeStreamEvent[StreamCallStartEvent](e)
	case "call.state":
		return decodeStreamEvent[StreamCallStateEvent](e)
	case "attempt.start":
		return decodeStreamEvent[StreamAttemptStartEvent](e)
	case "reset":
		return decodeStreamEvent[StreamResetEvent](e)
	case "gap":
		return decodeStreamEvent[StreamGapEvent](e)
	case "block.start":
		return decodeStreamEvent[StreamBlockStartEvent](e)
	case "block.delta":
		return decodeStreamEvent[StreamBlockDeltaEvent](e)
	case "block.stop":
		return decodeStreamEvent[StreamBlockStopEvent](e)
	case "call.end":
		return decodeStreamEvent[StreamCallEndEvent](e)
	case "call.detached":
		return decodeStreamEvent[StreamCallDetachedEvent](e)
	default:
		return StreamEventUnknown{Type: e.Type, Data: e.Data}, nil
	}
}

func decodeStreamEvent[T any](e StreamEvent) (any, error) {
	var value T
	if err := json.Unmarshal(e.Data, &value); err != nil {
		return nil, fmt.Errorf("gearbox: decode %s event: %w", e.Type, err)
	}
	return &value, nil
}

type streamState struct {
	callID         string
	cursor         string
	idempotencyKey string
}

func (s *streamState) err(err error) *StreamError {
	return &StreamError{
		Err:            err,
		IdempotencyKey: s.idempotencyKey,
		CallID:         s.callID,
		Cursor:         s.cursor,
	}
}

// StreamCall accepts a Call with delivery stream and yields its events. The
// request is sent on the first range and the iterator is single use.
func (c *Client) StreamCall(ctx context.Context, req *CallRequest, opts ...CallOption) iter.Seq2[StreamEvent, error] {
	var o callOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	var key string
	var setupErr error
	if req == nil {
		setupErr = errors.New("gearbox: nil CallRequest")
	} else if o.idempotencyKey != "" {
		key = o.idempotencyKey
	} else {
		key, setupErr = NewIdempotencyKey()
	}
	var used atomic.Bool
	return func(yield func(StreamEvent, error) bool) {
		state := &streamState{idempotencyKey: key}
		if !used.CompareAndSwap(false, true) {
			yield(StreamEvent{}, state.err(ErrStreamUsed))
			return
		}
		if setupErr != nil {
			yield(StreamEvent{}, state.err(setupErr))
			return
		}
		body, header, err := c.streamCallRequest(req, o)
		if err != nil {
			yield(StreamEvent{}, state.err(err))
			return
		}
		c.readStream(ctx, http.MethodPost, c.endpoint("v1", "calls"), body, header, state, yield)
	}
}

func (c *Client) streamCallRequest(req *CallRequest, o callOptions) ([]byte, http.Header, error) {
	copied := *req
	delivery := CallRequestDeliveryStream
	copied.Delivery = &delivery
	body, err := json.Marshal(&copied)
	if err != nil {
		return nil, nil, fmt.Errorf("gearbox: encode request: %w", err)
	}
	header := http.Header{}
	credentials := o.credentials
	if credentials == nil {
		credentials = c.creds
	}
	if len(credentials) > 0 {
		value, err := credentials.header()
		if err != nil {
			return nil, nil, err
		}
		header.Set("Gearbox-Credentials", value)
	}
	return body, header, nil
}

// AttachStream attaches to a Call's event stream from cursor. The cursor starts
// at the supplied value and advances only on numbered frames.
func (c *Client) AttachStream(ctx context.Context, callID string, cursor string) iter.Seq2[StreamEvent, error] {
	var used atomic.Bool
	return func(yield func(StreamEvent, error) bool) {
		state := &streamState{callID: callID, cursor: cursor}
		if !used.CompareAndSwap(false, true) {
			yield(StreamEvent{}, state.err(ErrStreamUsed))
			return
		}
		header := http.Header{}
		if cursor != "" {
			header.Set("Last-Event-ID", cursor)
		}
		c.readStream(ctx, http.MethodGet, c.endpoint("v1", "calls", callID, "events"), nil, header, state, yield)
	}
}

func (c *Client) readStream(
	ctx context.Context,
	method, url string,
	body []byte,
	header http.Header,
	state *streamState,
	yield func(StreamEvent, error) bool,
) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, method, url, reader)
	if err != nil {
		yield(StreamEvent{}, state.err(err))
		return
	}
	token, err := c.auth(ctx)
	if err != nil {
		yield(StreamEvent{}, state.err(fmt.Errorf("%w: %w", errTokenSource, err)))
		return
	}
	if token == "" {
		yield(StreamEvent{}, state.err(fmt.Errorf("%w: returned an empty token", errTokenSource)))
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("User-Agent", c.userAgent)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if state.idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", state.idempotencyKey)
	}
	for key, values := range header {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}
	httpClient := &http.Client{
		Transport: c.transport,
		Timeout:   0,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	idle := c.streamIdleTimeout
	if idle <= 0 {
		idle = defaultStreamIdleTimeout
	}
	var (
		headerMu      sync.Mutex
		headerTimer   *time.Timer
		headerExpired bool
		headerSettled bool
	)
	armHeaderTimer := func() {
		headerMu.Lock()
		defer headerMu.Unlock()
		if headerSettled || headerExpired {
			return
		}
		if headerTimer != nil {
			if headerTimer.Stop() {
				headerTimer.Reset(idle)
			}
			return
		}
		headerTimer = time.AfterFunc(idle, func() {
			headerMu.Lock()
			if headerSettled {
				headerMu.Unlock()
				return
			}
			headerExpired = true
			headerMu.Unlock()
			cancel()
		})
	}
	trace := &httptrace.ClientTrace{
		WroteRequest: func(httptrace.WroteRequestInfo) { armHeaderTimer() },
	}
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), trace))
	resp, err := httpClient.Do(req)
	headerMu.Lock()
	headerSettled = true
	expired := headerExpired
	timer := headerTimer
	headerMu.Unlock()
	if timer != nil {
		timer.Stop()
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			yield(StreamEvent{}, state.err(ctxErr))
			return
		}
		if expired {
			yield(StreamEvent{}, state.err(fmt.Errorf("%w: no headers for %s", ErrStreamInterrupted, idle)))
			return
		}
		yield(StreamEvent{}, state.err(fmt.Errorf("gearbox: %s %s: %w", method, url, err)))
		return
	}
	if expired {
		resp.Body.Close()
		yield(StreamEvent{}, state.err(fmt.Errorf("%w: no headers for %s", ErrStreamInterrupted, idle)))
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		problem := decodeProblem(resp)
		if problem.CallID != "" && state.callID == "" {
			state.callID = problem.CallID
		}
		yield(StreamEvent{}, state.err(problem))
		return
	}
	c.readEvents(ctx, resp.Body, state, yield)
}

func (c *Client) readEvents(
	ctx context.Context,
	body io.ReadCloser,
	state *streamState,
	yield func(StreamEvent, error) bool,
) {
	idle := c.streamIdleTimeout
	if idle <= 0 {
		idle = defaultStreamIdleTimeout
	}
	var idleExpired atomic.Bool
	timer := time.AfterFunc(idle, func() {
		idleExpired.Store(true)
		_ = body.Close()
	})
	timer.Stop()
	defer timer.Stop()

	reader := bufio.NewReaderSize(body, 4096)
	maxLine := c.maxResponseBytes + 16
	firstLine := true
	var (
		eventType string
		eventID   string
		data      []byte
		hasData   bool
	)
	resetFrame := func() {
		eventType = ""
		eventID = ""
		data = nil
		hasData = false
	}
	for {
		timer.Reset(idle)
		line, err := readStreamLine(reader, maxLine)
		timer.Stop()
		if err != nil {
			switch {
			case ctx.Err() != nil:
				yield(StreamEvent{}, state.err(ctx.Err()))
			case idleExpired.Load():
				yield(StreamEvent{}, state.err(fmt.Errorf("%w: no data for %s", ErrStreamInterrupted, idle)))
			case errors.Is(err, ErrStreamEventTooLarge):
				yield(StreamEvent{}, state.err(c.streamEventTooLargeError()))
			case errors.Is(err, io.EOF):
				yield(StreamEvent{}, state.err(ErrStreamInterrupted))
			default:
				yield(StreamEvent{}, state.err(fmt.Errorf("%w: %w", ErrStreamInterrupted, err)))
			}
			return
		}
		line = bytes.TrimSuffix(line, []byte("\n"))
		line = bytes.TrimSuffix(line, []byte("\r"))
		if firstLine {
			line = bytes.TrimPrefix(line, []byte("\xEF\xBB\xBF"))
			firstLine = false
		}
		if len(line) == 0 {
			if eventType == "" && !hasData {
				resetFrame()
				continue
			}
			ev := StreamEvent{ID: eventID, Type: eventType, Data: json.RawMessage(data)}
			if ev.Type == "" && hasData {
				var probe struct {
					Type string `json:"type"`
				}
				if json.Unmarshal(ev.Data, &probe) == nil {
					ev.Type = probe.Type
				}
			}
			if ev.ID != "" {
				state.cursor = ev.ID
			}
			switch ev.Type {
			case "call.start", "call.end", "call.detached":
				var probe struct {
					ID string `json:"id"`
				}
				if json.Unmarshal(ev.Data, &probe) == nil && probe.ID != "" {
					state.callID = probe.ID
				}
			}
			resetFrame()
			if !yield(ev, nil) {
				return
			}
			if ev.Type == "call.end" || ev.Type == "call.detached" {
				return
			}
			continue
		}
		if line[0] == ':' {
			continue
		}
		field, value, found := bytes.Cut(line, []byte(":"))
		if found && len(value) > 0 && value[0] == ' ' {
			value = value[1:]
		}
		switch string(field) {
		case "event":
			eventType = string(value)
		case "id":
			if !bytes.ContainsRune(value, 0) {
				eventID = string(value)
			}
		case "data":
			if hasData {
				data = append(data, '\n')
			}
			data = append(data, value...)
			hasData = true
			if len(data) > c.maxResponseBytes {
				yield(StreamEvent{}, state.err(c.streamEventTooLargeError()))
				return
			}
		}
	}
}

func readStreamLine(reader *bufio.Reader, max int) ([]byte, error) {
	var line []byte
	for {
		chunk, err := reader.ReadSlice('\n')
		if len(line)+len(chunk) > max {
			return nil, ErrStreamEventTooLarge
		}
		line = append(line, chunk...)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			if len(line) > 0 {
				return line, nil
			}
			return nil, io.EOF
		}
		return line, err
	}
}

func (c *Client) streamEventTooLargeError() error {
	return fmt.Errorf("%w: event exceeds the %d-byte limit; raise WithMaxResponseBytes", ErrStreamEventTooLarge, c.maxResponseBytes)
}
