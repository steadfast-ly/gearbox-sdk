package contract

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
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/steadfast-ly/gearbox-sdk/gearbox"
)

const (
	streamFamily  = "stream-stub"
	streamVersion = "1"
	bedrockSecret = "bedrock-api-key-stub!"
)

type streamFormat struct {
	provider    string
	deployment  string
	route       string
	syncRoute   string
	credentials gearbox.Credentials
	tls         bool
}

var streamFormats = []streamFormat{
	{
		provider:   "openai",
		deployment: "contract-stream-openai",
		route:      "/v1/chat/completions",
		syncRoute:  "/v1/chat/completions",
	},
	{
		provider:   "anthropic",
		deployment: "contract-stream-anthropic",
		route:      "/v1/messages",
		syncRoute:  "/v1/messages",
	},
	{
		provider:    "bedrock",
		deployment:  "contract-stream-bedrock",
		route:       "/model/contract-model/converse-stream",
		syncRoute:   "/model/contract-model/converse",
		credentials: gearbox.Credentials{"bedrock": gearbox.BedrockShortTermKey(bedrockSecret)},
		tls:         true,
	},
}

func streamClient(t *testing.T, opts ...gearbox.Option) *gearbox.Client {
	t.Helper()
	return mustClient(t, testEnv.URL, testEnv.KeyStream, opts...)
}

func streamTextRequest(provider, text string) *gearbox.CallRequest {
	return &gearbox.CallRequest{
		Model: gearbox.Selector(streamFamily,
			gearbox.SelectorVersion(streamVersion),
			gearbox.SelectorProvider(provider)),
		Messages: []gearbox.Message{{
			Role:    gearbox.MessageRoleUser,
			Content: []gearbox.ContentBlock{{Type: gearbox.ContentBlockTypeText, Text: &text}},
		}},
	}
}

func aliasRequest(alias, text string) *gearbox.CallRequest {
	return &gearbox.CallRequest{
		Model: gearbox.Alias(alias),
		Messages: []gearbox.Message{{
			Role:    gearbox.MessageRoleUser,
			Content: []gearbox.ContentBlock{{Type: gearbox.ContentBlockTypeText, Text: &text}},
		}},
	}
}

func streamOptions(f streamFormat, extra ...gearbox.CallOption) []gearbox.CallOption {
	opts := make([]gearbox.CallOption, 0, len(extra)+1)
	if len(f.credentials) > 0 {
		opts = append(opts, gearbox.WithCallCredentials(f.credentials))
	}
	return append(opts, extra...)
}

func collectEvents(seq iter.Seq2[gearbox.StreamEvent, error]) ([]gearbox.StreamEvent, error) {
	var events []gearbox.StreamEvent
	for ev, err := range seq {
		if err != nil {
			return events, err
		}
		events = append(events, ev)
	}
	return events, nil
}

func decodeEvent(t *testing.T, ev gearbox.StreamEvent) any {
	t.Helper()
	value, err := ev.Decode()
	if err != nil {
		t.Fatalf("decode %s: %v", ev.Type, err)
	}
	return value
}

func requireCallStart(t *testing.T, events []gearbox.StreamEvent) *gearbox.StreamCallStartEvent {
	t.Helper()
	if len(events) == 0 || events[0].Type != "call.start" {
		t.Fatalf("first event = %+v, want call.start", events)
	}
	ev, ok := decodeEvent(t, events[0]).(*gearbox.StreamCallStartEvent)
	if !ok {
		t.Fatalf("decode call.start = %T", decodeEvent(t, events[0]))
	}
	return ev
}

func requireCallEnd(t *testing.T, events []gearbox.StreamEvent) *gearbox.StreamCallEndEvent {
	t.Helper()
	if len(events) == 0 || events[len(events)-1].Type != "call.end" {
		t.Fatalf("last event = %+v, want call.end", events)
	}
	ev, ok := decodeEvent(t, events[len(events)-1]).(*gearbox.StreamCallEndEvent)
	if !ok {
		t.Fatalf("decode call.end = %T", decodeEvent(t, events[len(events)-1]))
	}
	return ev
}

func eventIndex(events []gearbox.StreamEvent, eventType string) int {
	for i, ev := range events {
		if ev.Type == eventType {
			return i
		}
	}
	return -1
}

func deltaText(t *testing.T, events []gearbox.StreamEvent) string {
	t.Helper()
	var b strings.Builder
	for _, ev := range events {
		if ev.Type != "block.delta" {
			continue
		}
		delta, ok := decodeEvent(t, ev).(*gearbox.StreamBlockDeltaEvent)
		if !ok {
			t.Fatalf("decode block.delta = %T", decodeEvent(t, ev))
		}
		if delta.Delta.Type == gearbox.StreamBlockDeltaEventDeltaTypeText && delta.Delta.Text != nil {
			b.WriteString(*delta.Delta.Text)
		}
	}
	return b.String()
}

func endText(t *testing.T, end *gearbox.StreamCallEndEvent) string {
	t.Helper()
	if end.Content == nil {
		t.Fatalf("call.end carries no content")
	}
	var b strings.Builder
	for _, block := range *end.Content {
		if block.Type == gearbox.ResponseBlockTypeText && block.Text != nil {
			b.WriteString(*block.Text)
		}
	}
	return b.String()
}

func assertAttempt(
	t *testing.T,
	attempts []gearbox.Attempt,
	index int,
	deployment string,
	rung int,
	state gearbox.AttemptState,
	outcome gearbox.AttemptOutcome,
) {
	t.Helper()
	if index >= len(attempts) {
		t.Fatalf("call has %d Attempts, want at least %d", len(attempts), index+1)
	}
	attempt := attempts[index]
	if attempt.Deployment != deployment || attempt.Rung != rung || attempt.State != state {
		t.Errorf("Attempt %d = deployment %q rung %d state %q, want %q/%d/%q",
			index+1, attempt.Deployment, attempt.Rung, attempt.State, deployment, rung, state)
	}
	if outcome == "" {
		if attempt.Outcome != nil {
			t.Errorf("Attempt %d outcome = %q, want none", index+1, *attempt.Outcome)
		}
	} else if attempt.Outcome == nil || *attempt.Outcome != outcome {
		t.Errorf("Attempt %d outcome = %v, want %q", index+1, attempt.Outcome, outcome)
	}
}

func assertHeldDeleteSettled(
	t *testing.T,
	end *gearbox.StreamCallEndEvent,
	readBack *gearbox.Call,
	deployment string,
) {
	t.Helper()
	switch end.State {
	case gearbox.CallStateCancelled, gearbox.CallStateSucceeded, gearbox.CallStateFailed:
	default:
		t.Fatalf("call.end state = %s, want a terminal state", end.State)
	}
	if end.State != readBack.State {
		t.Fatalf("call.end state = %s, read-back = %s", end.State, readBack.State)
	}
	if len(end.Attempts) != 1 || len(readBack.Attempts) != 1 {
		t.Fatalf("Attempts = %d/%d, want 1", len(end.Attempts), len(readBack.Attempts))
	}
	attempt, readAttempt := end.Attempts[0], readBack.Attempts[0]
	if attempt.Deployment != deployment || attempt.Rung != 0 {
		t.Fatalf("Attempt = deployment %q rung %d, want %q/0",
			attempt.Deployment, attempt.Rung, deployment)
	}
	if readAttempt.Deployment != attempt.Deployment || readAttempt.Rung != attempt.Rung ||
		readAttempt.State != attempt.State || !sameOutcome(attempt.Outcome, readAttempt.Outcome) {
		t.Fatalf("call.end Attempt = %+v, read-back = %+v", attempt, readAttempt)
	}
	switch end.State {
	case gearbox.CallStateCancelled:
		if attempt.State != gearbox.AttemptStateFailed || attempt.Outcome == nil ||
			*attempt.Outcome != gearbox.AttemptOutcomeCancelled {
			t.Fatalf("cancelled Call Attempt = %+v, want failed/cancelled", attempt)
		}
	case gearbox.CallStateSucceeded:
		if attempt.State != gearbox.AttemptStateSucceeded || attempt.Outcome != nil {
			t.Fatalf("succeeded Call Attempt = %+v, want succeeded with no outcome", attempt)
		}
	case gearbox.CallStateFailed:
		if attempt.State != gearbox.AttemptStateFailed {
			t.Fatalf("failed Call Attempt = %+v, want failed", attempt)
		}
	}
}

func sameOutcome(a, b *gearbox.AttemptOutcome) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func assertStubRoute(t *testing.T, record stubCall, f streamFormat, stream bool) {
	t.Helper()
	wantRoute := f.syncRoute
	if stream {
		wantRoute = f.route
	}
	if record.Route != wantRoute || record.Stream != stream || record.TLS != f.tls {
		t.Errorf("stub record = route %q stream %v tls %v, want %q/%v/%v",
			record.Route, record.Stream, record.TLS, wantRoute, stream, f.tls)
	}
}

func streamErrorOf(t *testing.T, err error) *gearbox.StreamError {
	t.Helper()
	var streamErr *gearbox.StreamError
	if !errors.As(err, &streamErr) {
		t.Fatalf("error = %T %v, want *gearbox.StreamError", err, err)
	}
	return streamErr
}

type methodRecorder struct {
	next    http.RoundTripper
	mu      sync.Mutex
	methods []string
}

func (m *methodRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	m.mu.Lock()
	m.methods = append(m.methods, req.Method)
	m.mu.Unlock()
	return m.next.RoundTrip(req)
}

func (m *methodRecorder) recorded() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.methods)
}

func (m *methodRecorder) has(method string) bool {
	return slices.Contains(m.recorded(), method)
}

func startStream(
	t *testing.T,
	ctx context.Context,
	seq iter.Seq2[gearbox.StreamEvent, error],
) (<-chan gearbox.StreamEvent, <-chan error) {
	t.Helper()
	events := make(chan gearbox.StreamEvent, 128)
	done := make(chan error, 1)
	go func() {
		defer close(events)
		for ev, err := range seq {
			if err != nil {
				done <- err
				return
			}
			events <- ev
		}
		done <- nil
	}()
	return events, done
}

func TestStreamTextMatchesSyncTwin(t *testing.T) {
	client := streamClient(t)
	ctx := testContext(t)
	for _, f := range streamFormats {
		t.Run(f.provider, func(t *testing.T) {
			mark := uniqueMarker(t)
			req := streamTextRequest(f.provider, mark+" hello")
			events, err := collectEvents(client.StreamCall(ctx, req, streamOptions(f)...))
			if err != nil {
				t.Fatalf("StreamCall: %v", err)
			}
			start := requireCallStart(t, events)
			if len(start.Resolved.Chain) == 0 || start.Resolved.Chain[0].Name != f.deployment {
				t.Fatalf("call.start chain = %+v, want %s", start.Resolved.Chain, f.deployment)
			}
			end := requireCallEnd(t, events)
			if end.State != gearbox.CallStateSucceeded {
				t.Fatalf("call.end state = %s, want succeeded", end.State)
			}
			if len(end.Attempts) != 1 {
				t.Fatalf("Attempts = %d, want 1", len(end.Attempts))
			}
			assertAttempt(t, end.Attempts, 0, f.deployment, 0, gearbox.AttemptStateSucceeded, "")
			if got := endText(t, end); got != "stub answer" {
				t.Errorf("streamed text = %q, want stub answer", got)
			}
			if got := deltaText(t, events); got != "stub answer" {
				t.Errorf("delta text = %q, want stub answer", got)
			}

			syncReq := streamTextRequest(f.provider, mark+" hello")
			syncResult, err := client.Run(ctx, syncReq, streamOptions(f)...)
			if err != nil {
				t.Fatalf("Run sync twin: %v", err)
			}
			syncCall := syncResult.Call
			if end.Charge != syncCall.Charge || end.Usage == nil || syncCall.Usage == nil ||
				*end.Usage != *syncCall.Usage {
				t.Errorf("stream usage/charge = %+v/%d, sync = %+v/%d",
					end.Usage, end.Charge, syncCall.Usage, syncCall.Charge)
			}
			if end.StopReason == nil || syncCall.StopReason == nil || *end.StopReason != *syncCall.StopReason {
				t.Errorf("stop_reason = %v, sync = %v", end.StopReason, syncCall.StopReason)
			}
			if end.Content == nil || syncCall.Content == nil ||
				!reflect.DeepEqual(*end.Content, *syncCall.Content) {
				t.Errorf("content blocks differ: stream=%+v sync=%+v", end.Content, syncCall.Content)
			}
			if syncCall.Usage == nil || syncCall.Usage.Input == 0 || syncCall.Usage.Output == 0 {
				t.Errorf("sync usage = %+v, want provider token counts", syncCall.Usage)
			}

			records := stubCallsFor(t, mark)
			if len(records) != 2 {
				t.Fatalf("stub saw %d requests, want 2 (stream and sync twin): %+v", len(records), records)
			}
			streamSeen, syncSeen := 0, 0
			for _, record := range records {
				switch record.Stream {
				case true:
					assertStubRoute(t, record, f, true)
					streamSeen++
				case false:
					assertStubRoute(t, record, f, false)
					syncSeen++
				}
			}
			if streamSeen != 1 || syncSeen != 1 {
				t.Errorf("stub records stream=%d sync=%d, want 1/1", streamSeen, syncSeen)
			}
		})
	}
}

func TestStreamToolDeltasAssemble(t *testing.T) {
	client := streamClient(t)
	ctx := testContext(t)
	for _, f := range streamFormats {
		t.Run(f.provider, func(t *testing.T) {
			mark := uniqueMarker(t)
			description := "look up a value"
			tools := []gearbox.Tool{{
				Name:        "lookup",
				Description: &description,
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"query": map[string]any{"type": "string"},
						"count": map[string]any{"type": "integer"},
					},
				},
			}}
			req := streamTextRequest(f.provider, "STREAM_TOOL "+mark)
			req.Tools = &tools
			events, err := collectEvents(client.StreamCall(ctx, req, streamOptions(f)...))
			if err != nil {
				t.Fatalf("StreamCall: %v", err)
			}
			end := requireCallEnd(t, events)
			if end.State != gearbox.CallStateSucceeded {
				t.Fatalf("call.end state = %s, want succeeded", end.State)
			}
			if len(end.Attempts) != 1 {
				t.Fatalf("Attempts = %d, want 1", len(end.Attempts))
			}
			assertAttempt(t, end.Attempts, 0, f.deployment, 0, gearbox.AttemptStateSucceeded, "")
			if end.StopReason == nil || *end.StopReason != gearbox.CallStopReasonToolUse {
				t.Fatalf("stop_reason = %v, want tool_use", end.StopReason)
			}

			var (
				partials  strings.Builder
				blockID   string
				blockName string
				started   bool
			)
			for _, ev := range events {
				switch ev.Type {
				case "block.start":
					start, ok := decodeEvent(t, ev).(*gearbox.StreamBlockStartEvent)
					if !ok {
						t.Fatalf("decode block.start = %T", decodeEvent(t, ev))
					}
					if start.Block.Type == gearbox.StreamBlockStartEventBlockTypeToolUse {
						started = true
						if start.Block.Id != nil {
							blockID = *start.Block.Id
						}
						if start.Block.Name != nil {
							blockName = *start.Block.Name
						}
					}
				case "block.delta":
					delta, ok := decodeEvent(t, ev).(*gearbox.StreamBlockDeltaEvent)
					if !ok {
						t.Fatalf("decode block.delta = %T", decodeEvent(t, ev))
					}
					if delta.Delta.Type == gearbox.StreamBlockDeltaEventDeltaTypeInputJson &&
						delta.Delta.PartialJson != nil {
						partials.WriteString(*delta.Delta.PartialJson)
					}
				}
			}
			if !started || blockID == "" || blockName != "lookup" {
				t.Fatalf("tool block start = started %v id %q name %q", started, blockID, blockName)
			}
			var assembled map[string]any
			if err := json.Unmarshal([]byte(partials.String()), &assembled); err != nil {
				t.Fatalf("assembled tool JSON %q: %v", partials.String(), err)
			}
			if end.Content == nil || len(*end.Content) != 1 {
				t.Fatalf("call.end content = %+v, want one tool_use block", end.Content)
			}
			block := (*end.Content)[0]
			if block.Type != gearbox.ResponseBlockTypeToolUse || block.Input == nil {
				t.Fatalf("call.end block = %+v, want tool_use with input", block)
			}
			if block.Id == nil || *block.Id != blockID || block.Name == nil || *block.Name != blockName {
				t.Errorf("call.end tool block id/name = %v/%v, want %q/%q", block.Id, block.Name, blockID, blockName)
			}
			if len(assembled) != len(*block.Input) || assembled["query"] != (*block.Input)["query"] ||
				assembled["count"] != (*block.Input)["count"] {
				t.Errorf("assembled input = %v, call.end input = %v", assembled, *block.Input)
			}
			records := stubCallsFor(t, mark)
			if len(records) != 1 {
				t.Fatalf("stub saw %d requests, want 1", len(records))
			}
			assertStubRoute(t, records[0], f, true)
			if records[0].Reply != "tool_call" || len(records[0].ToolNames) != 1 ||
				records[0].ToolNames[0] != "lookup" {
				t.Errorf("stub record = %+v, want one lookup tool call", records[0])
			}
		})
	}
}

func TestStreamErrorRetriesSameRung(t *testing.T) {
	client := streamClient(t)
	ctx := testContext(t)
	for _, f := range streamFormats {
		t.Run(f.provider, func(t *testing.T) {
			mark := uniqueMarker(t)
			req := streamTextRequest(f.provider, "STREAM_ERROR:"+mark+" "+mark)
			never := gearbox.CallRequestOnAmbiguousNever
			req.OnAmbiguous = &never
			events, err := collectEvents(client.StreamCall(ctx, req, streamOptions(f)...))
			if err != nil {
				t.Fatalf("StreamCall: %v", err)
			}
			end := requireCallEnd(t, events)
			if end.State != gearbox.CallStateSucceeded {
				t.Fatalf("call.end state = %s, want succeeded", end.State)
			}
			if len(end.Attempts) != 2 {
				t.Fatalf("Attempts = %d, want exactly 2", len(end.Attempts))
			}
			assertAttempt(t, end.Attempts, 0, f.deployment, 0, gearbox.AttemptStateFailed,
				gearbox.AttemptOutcomeProviderError)
			assertAttempt(t, end.Attempts, 1, f.deployment, 0, gearbox.AttemptStateSucceeded, "")

			deltaIndex := eventIndex(events, "block.delta")
			resetIndex := eventIndex(events, "reset")
			if deltaIndex < 0 || resetIndex < 0 || deltaIndex >= resetIndex {
				t.Fatalf("events = %v, want block.delta before reset", eventTypes(events))
			}
			reset, ok := decodeEvent(t, events[resetIndex]).(*gearbox.StreamResetEvent)
			if !ok {
				t.Fatalf("decode reset = %T", decodeEvent(t, events[resetIndex]))
			}
			if reset.Attempt != 2 || reset.Rung != 0 || reset.Purpose != gearbox.AttemptPurposeInitial {
				t.Errorf("reset = %+v, want attempt 2 initial on rung 0", reset)
			}
			var secondAttempt *gearbox.StreamAttemptStartEvent
			for _, ev := range events[resetIndex+1:] {
				if ev.Type != "attempt.start" {
					continue
				}
				attempt, ok := decodeEvent(t, ev).(*gearbox.StreamAttemptStartEvent)
				if !ok {
					t.Fatalf("decode attempt.start = %T", decodeEvent(t, ev))
				}
				if attempt.Number == 2 {
					secondAttempt = attempt
					break
				}
			}
			if secondAttempt == nil || secondAttempt.Deployment != f.deployment || secondAttempt.Rung != 0 {
				t.Fatalf("Attempt 2 start = %+v, want %s on rung 0", secondAttempt, f.deployment)
			}

			readBack, err := client.GetCall(ctx, end.Id.String())
			if err != nil {
				t.Fatalf("GetCall: %v", err)
			}
			if readBack.State != gearbox.CallStateSucceeded || len(readBack.Attempts) != 2 {
				t.Fatalf("read-back = %s with %d Attempts", readBack.State, len(readBack.Attempts))
			}
			assertAttempt(t, readBack.Attempts, 0, f.deployment, 0, gearbox.AttemptStateFailed,
				gearbox.AttemptOutcomeProviderError)
			assertAttempt(t, readBack.Attempts, 1, f.deployment, 0, gearbox.AttemptStateSucceeded, "")

			records := stubCallsFor(t, mark)
			if len(records) != 2 {
				t.Fatalf("stub saw %d requests, want 2", len(records))
			}
			for _, record := range records {
				assertStubRoute(t, record, f, true)
			}
		})
	}
}

func TestStreamCutAmbiguousPolicies(t *testing.T) {
	client := streamClient(t)
	ctx := testContext(t)
	for _, f := range streamFormats {
		t.Run(f.provider, func(t *testing.T) {
			t.Run("retry_once", func(t *testing.T) {
				mark := uniqueMarker(t)
				req := streamTextRequest(f.provider, "STREAM_CUT:"+mark+" "+mark)
				retryOnce := gearbox.CallRequestOnAmbiguousRetryOnce
				req.OnAmbiguous = &retryOnce
				events, err := collectEvents(client.StreamCall(ctx, req, streamOptions(f)...))
				if err != nil {
					t.Fatalf("StreamCall: %v", err)
				}
				end := requireCallEnd(t, events)
				if end.State != gearbox.CallStateSucceeded {
					t.Fatalf("call.end state = %s, want succeeded", end.State)
				}
				if len(end.Attempts) != 2 {
					t.Fatalf("Attempts = %d, want 2", len(end.Attempts))
				}
				assertAttempt(t, end.Attempts, 0, f.deployment, 0, gearbox.AttemptStateFailed,
					gearbox.AttemptOutcomeAmbiguous)
				assertAttempt(t, end.Attempts, 1, f.deployment, 0, gearbox.AttemptStateSucceeded, "")
				deltaIndex := eventIndex(events, "block.delta")
				resetIndex := eventIndex(events, "reset")
				if deltaIndex < 0 || resetIndex < 0 || deltaIndex >= resetIndex {
					t.Fatalf("events = %v, want block.delta before reset", eventTypes(events))
				}
				reset, ok := decodeEvent(t, events[resetIndex]).(*gearbox.StreamResetEvent)
				if !ok || reset.Attempt != 2 || reset.Rung != 0 {
					t.Fatalf("reset = %#v, want attempt 2 on rung 0", decodeEvent(t, events[resetIndex]))
				}
				records := stubCallsFor(t, mark)
				if len(records) != 2 {
					t.Fatalf("stub saw %d requests, want 2", len(records))
				}
				for _, record := range records {
					assertStubRoute(t, record, f, true)
				}
			})
			t.Run("never", func(t *testing.T) {
				mark := uniqueMarker(t)
				req := streamTextRequest(f.provider, "STREAM_CUT:"+mark+" "+mark)
				never := gearbox.CallRequestOnAmbiguousNever
				req.OnAmbiguous = &never
				events, err := collectEvents(client.StreamCall(ctx, req, streamOptions(f)...))
				if err != nil {
					t.Fatalf("StreamCall: %v", err)
				}
				if eventIndex(events, "reset") >= 0 {
					t.Fatalf("events = %v, want no reset under on_ambiguous never", eventTypes(events))
				}
				if eventIndex(events, "block.delta") < 0 {
					t.Fatalf("events = %v, want a block.delta before call.end", eventTypes(events))
				}
				end := requireCallEnd(t, events)
				if end.State != gearbox.CallStateFailed || !end.Ambiguous {
					t.Fatalf("call.end = %s ambiguous=%v, want failed ambiguous", end.State, end.Ambiguous)
				}
				if len(end.Attempts) != 1 {
					t.Fatalf("Attempts = %d, want 1", len(end.Attempts))
				}
				assertAttempt(t, end.Attempts, 0, f.deployment, 0, gearbox.AttemptStateFailed,
					gearbox.AttemptOutcomeAmbiguous)
				if end.Error == nil || !strings.HasSuffix(end.Error.Type, "/ambiguous") {
					t.Fatalf("call.end error = %+v, want ambiguous", end.Error)
				}
				readBack, err := client.GetCall(ctx, end.Id.String())
				if err != nil {
					t.Fatalf("GetCall: %v", err)
				}
				if readBack.State != gearbox.CallStateFailed || len(readBack.Attempts) != 1 {
					t.Fatalf("read-back = %s with %d Attempts, want failed/1", readBack.State, len(readBack.Attempts))
				}
				assertAttempt(t, readBack.Attempts, 0, f.deployment, 0, gearbox.AttemptStateFailed,
					gearbox.AttemptOutcomeAmbiguous)
				records := stubCallsFor(t, mark)
				if len(records) != 1 {
					t.Fatalf("stub saw %d requests, want 1", len(records))
				}
				assertStubRoute(t, records[0], f, true)
			})
		})
	}
}

func eventTypes(events []gearbox.StreamEvent) []string {
	types := make([]string, 0, len(events))
	for _, ev := range events {
		types = append(types, ev.Type)
	}
	return types
}

func TestStreamDetachLeavesCallRunning(t *testing.T) {
	recorder := &methodRecorder{next: newTransport(testEnv.CAFile)}
	client := streamClient(t, gearbox.WithTransport(recorder))
	mark := uniqueMarker(t)
	t.Cleanup(func() { releaseHolds(t, mark) })
	req := streamTextRequest("openai", "STREAM_HOLD:"+mark+" "+mark)
	ctx, cancel := context.WithCancel(testContext(t))
	defer cancel()
	var callID string
	var gotDelta bool
	for ev, err := range client.StreamCall(ctx, req) {
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("StreamCall after cancel: %v", err)
			}
			break
		}
		if ev.Type == "call.start" {
			start, ok := decodeEvent(t, ev).(*gearbox.StreamCallStartEvent)
			if !ok {
				t.Fatalf("decode call.start = %T", decodeEvent(t, ev))
			}
			callID = start.Id.String()
		}
		if ev.Type == "block.delta" {
			gotDelta = true
			cancel()
		}
	}
	if !gotDelta || callID == "" {
		t.Fatalf("stream saw delta=%v call=%q", gotDelta, callID)
	}
	if recorder.has(http.MethodDelete) {
		t.Fatalf("detach sent DELETE; methods = %v", recorder.recorded())
	}
	call, err := client.GetCall(testContext(t), callID)
	if err != nil {
		t.Fatalf("GetCall: %v", err)
	}
	if call.State != gearbox.CallStateRunning {
		t.Fatalf("Call state after detach = %s, want running", call.State)
	}
	releaseHolds(t, mark)
	call, err = client.WaitCall(testContext(t), callID)
	if err != nil {
		t.Fatalf("WaitCall: %v", err)
	}
	if call.State != gearbox.CallStateSucceeded || callText(t, call) != "stub answer" {
		t.Fatalf("Call = %s %q, want succeeded stub answer", call.State, callText(t, call))
	}
	if len(call.Attempts) != 1 {
		t.Fatalf("Attempts = %d, want 1", len(call.Attempts))
	}
	assertAttempt(t, call.Attempts, 0, streamFormats[0].deployment, 0, gearbox.AttemptStateSucceeded, "")
	if recorder.has(http.MethodDelete) {
		t.Fatalf("detach sent DELETE; methods = %v", recorder.recorded())
	}
	records := stubCallsFor(t, mark)
	if len(records) != 1 {
		t.Fatalf("stub saw %d requests, want 1", len(records))
	}
	assertStubRoute(t, records[0], streamFormats[0], true)
}

func TestStreamDeleteBeforeDispatch(t *testing.T) {
	client := streamClient(t)
	bedrock := streamFormats[2]
	markA := uniqueMarker(t)
	markB := uniqueMarker(t)
	t.Cleanup(func() {
		releaseHolds(t, markA)
		releaseHolds(t, markB)
	})

	reqA := streamTextRequest("bedrock", "STREAM_HOLD:"+markA+" "+markA)
	ctxA, cancelA := context.WithCancel(testContext(t))
	var callA string
	for ev, err := range client.StreamCall(ctxA, reqA, streamOptions(bedrock)...) {
		if err != nil {
			t.Fatalf("held stream: %v", err)
		}
		if ev.Type == "call.start" {
			start, ok := decodeEvent(t, ev).(*gearbox.StreamCallStartEvent)
			if !ok {
				t.Fatalf("decode call.start = %T", decodeEvent(t, ev))
			}
			callA = start.Id.String()
		}
		if ev.Type == "block.delta" {
			break
		}
	}
	cancelA()
	if callA == "" {
		t.Fatal("held Call never started")
	}

	reqB := streamTextRequest("bedrock", markB+" queued")
	ctxB, cancelB := context.WithCancel(testContext(t))
	defer cancelB()
	eventsB, doneB := startStream(t, ctxB, client.StreamCall(ctxB, reqB, streamOptions(bedrock)...))
	var callB string
	var seenB []gearbox.StreamEvent
	for ev := range eventsB {
		seenB = append(seenB, ev)
		if ev.Type == "call.start" {
			start, ok := decodeEvent(t, ev).(*gearbox.StreamCallStartEvent)
			if !ok {
				t.Fatalf("decode call.start = %T", decodeEvent(t, ev))
			}
			callB = start.Id.String()
			break
		}
	}
	if callB == "" {
		t.Fatal("queued Call never started")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		queued, err := client.GetCall(testContext(t), callB)
		if err != nil {
			t.Fatalf("GetCall queued: %v", err)
		}
		if queued.State == gearbox.CallStateWaiting && len(queued.Attempts) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("queued Call state = %s with %d Attempts, want waiting/0", queued.State, len(queued.Attempts))
		}
		time.Sleep(20 * time.Millisecond)
	}
	deleted, err := client.CancelCall(testContext(t), callB)
	if err != nil {
		t.Fatalf("CancelCall: %v", err)
	}
	if deleted.State != gearbox.CallStateCancelled && deleted.State != gearbox.CallStateWaiting &&
		deleted.State != gearbox.CallStateRunning {
		t.Fatalf("DELETE state = %s, want cancelled or a non-terminal state settling to it", deleted.State)
	}
	for ev := range eventsB {
		seenB = append(seenB, ev)
	}
	if err := <-doneB; err != nil {
		t.Fatalf("queued stream: %v", err)
	}
	endB := requireCallEnd(t, seenB)
	if endB.State != gearbox.CallStateCancelled {
		t.Fatalf("queued call.end = %s, want cancelled", endB.State)
	}
	readB, err := client.GetCall(testContext(t), callB)
	if err != nil {
		t.Fatalf("GetCall queued after DELETE: %v", err)
	}
	if readB.State != gearbox.CallStateCancelled || len(readB.Attempts) != 0 {
		t.Fatalf("queued read-back = %s with %d Attempts, want cancelled/0", readB.State, len(readB.Attempts))
	}
	if records := stubCallsFor(t, markB); len(records) != 0 {
		t.Fatalf("queued Call dispatched to the stub: %+v", records)
	}

	releaseHolds(t, markA)
	readA, err := client.WaitCall(testContext(t), callA)
	if err != nil {
		t.Fatalf("WaitCall held: %v", err)
	}
	if readA.State != gearbox.CallStateSucceeded {
		t.Fatalf("held Call state = %s, want succeeded", readA.State)
	}
	if len(readA.Attempts) != 1 {
		t.Fatalf("held Call Attempts = %d, want 1", len(readA.Attempts))
	}
	assertAttempt(t, readA.Attempts, 0, bedrock.deployment, 0, gearbox.AttemptStateSucceeded, "")
	recordsA := stubCallsFor(t, markA)
	if len(recordsA) != 1 {
		t.Fatalf("held Call stub requests = %d, want 1", len(recordsA))
	}
	assertStubRoute(t, recordsA[0], bedrock, true)
}

func TestStreamDeleteHeldAttempt(t *testing.T) {
	client := streamClient(t)
	mark := uniqueMarker(t)
	t.Cleanup(func() { releaseHolds(t, mark) })
	req := streamTextRequest("openai", "STREAM_HOLD:"+mark+" "+mark)
	ctx, cancel := context.WithCancel(testContext(t))
	defer cancel()
	eventsCh, done := startStream(t, ctx, client.StreamCall(ctx, req))
	var callID string
	var events []gearbox.StreamEvent
	for ev := range eventsCh {
		events = append(events, ev)
		if ev.Type == "call.start" {
			start, ok := decodeEvent(t, ev).(*gearbox.StreamCallStartEvent)
			if !ok {
				t.Fatalf("decode call.start = %T", decodeEvent(t, ev))
			}
			callID = start.Id.String()
		}
		if ev.Type == "block.delta" {
			break
		}
	}
	if callID == "" {
		t.Fatal("held Call never started")
	}
	if _, err := client.CancelCall(testContext(t), callID); err != nil {
		t.Fatalf("CancelCall: %v", err)
	}
	drained := make(chan struct{})
	go func() {
		for ev := range eventsCh {
			events = append(events, ev)
		}
		close(drained)
	}()
	select {
	case <-drained:
	case <-time.After(30 * time.Second):
		t.Fatal("held stream did not end after DELETE; DELETE must cancel the worker")
	}
	if err := <-done; err != nil {
		t.Fatalf("stream after DELETE: %v", err)
	}
	end := requireCallEnd(t, events)
	readBack, err := client.GetCall(testContext(t), callID)
	if err != nil {
		t.Fatalf("GetCall: %v", err)
	}
	assertHeldDeleteSettled(t, end, readBack, "contract-stream-openai")
	records := stubCallsFor(t, mark)
	if len(records) != 1 {
		t.Fatalf("stub saw %d requests, want 1", len(records))
	}
	assertStubRoute(t, records[0], streamFormats[0], true)
}

type methodLogTransport struct {
	next http.RoundTripper
	path string
	mu   sync.Mutex
}

func (m *methodLogTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	m.mu.Lock()
	file, err := os.OpenFile(m.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err == nil {
		_, _ = fmt.Fprintln(file, req.Method)
		_ = file.Close()
	}
	m.mu.Unlock()
	return m.next.RoundTrip(req)
}

func runStreamChild() error {
	mark := os.Getenv("GEARBOX_CONTRACT_STREAM_CHILD_MARKER")
	logPath := os.Getenv("GEARBOX_CONTRACT_STREAM_CHILD_LOG")
	client, err := gearbox.New(testEnv.URL, gearbox.StaticToken(testEnv.KeyStream),
		gearbox.WithTransport(&methodLogTransport{next: newTransport(testEnv.CAFile), path: logPath}))
	if err != nil {
		return err
	}
	req := streamTextRequest("openai", "STREAM_HOLD:"+mark+" "+mark)
	var callID string
	for ev, err := range client.StreamCall(context.Background(), req) {
		if err != nil {
			return err
		}
		switch ev.Type {
		case "call.start":
			value, err := ev.Decode()
			if err != nil {
				return err
			}
			if start, ok := value.(*gearbox.StreamCallStartEvent); ok {
				callID = start.Id.String()
			}
		case "block.delta":
			fmt.Printf("READY %s\n", callID)
			_ = os.Stdout.Sync()
		case "call.end":
			return nil
		}
	}
	return nil
}

func TestStreamProcessShutdownChild(t *testing.T) {
	client := streamClient(t)
	mark := uniqueMarker(t)
	t.Cleanup(func() { releaseHolds(t, mark) })
	logPath := filepath.Join(t.TempDir(), "methods.log")
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(),
		"GEARBOX_CONTRACT_STREAM_CHILD_MARKER="+mark,
		"GEARBOX_CONTRACT_STREAM_CHILD_LOG="+logPath,
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	ready := make(chan string, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "READY ") {
				ready <- strings.TrimSpace(strings.TrimPrefix(line, "READY "))
				return
			}
		}
		close(ready)
	}()
	var callID string
	select {
	case id, ok := <-ready:
		if ok {
			callID = id
		}
	case <-time.After(20 * time.Second):
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatal("child process did not report READY within 20s")
	}
	if callID == "" {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatal("child process never reported READY with a Call id")
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("kill child: %v", err)
	}
	_ = cmd.Wait()
	call, err := client.GetCall(testContext(t), callID)
	if err != nil {
		t.Fatalf("GetCall after child kill: %v", err)
	}
	if call.State.Terminal() {
		t.Fatalf("Call state after child kill = %s, want still running", call.State)
	}
	methods, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read child method log: %v", err)
	}
	if !strings.Contains(string(methods), "POST") || strings.Contains(string(methods), "DELETE") {
		t.Fatalf("child methods = %q, want POST and no DELETE", methods)
	}
	releaseHolds(t, mark)
	call, err = client.WaitCall(testContext(t), callID)
	if err != nil {
		t.Fatalf("WaitCall: %v", err)
	}
	if call.State != gearbox.CallStateSucceeded {
		t.Fatalf("Call state after release = %s, want succeeded", call.State)
	}
	if len(call.Attempts) != 1 {
		t.Fatalf("Attempts = %d, want 1", len(call.Attempts))
	}
	assertAttempt(t, call.Attempts, 0, streamFormats[0].deployment, 0, gearbox.AttemptStateSucceeded, "")
	records := stubCallsFor(t, mark)
	if len(records) != 1 {
		t.Fatalf("stub saw %d requests, want 1", len(records))
	}
	assertStubRoute(t, records[0], streamFormats[0], true)
}

func TestStreamCursorKeepsSuppliedCursor(t *testing.T) {
	client := streamClient(t)
	mark := uniqueMarker(t)
	t.Cleanup(func() { releaseHolds(t, mark) })
	req := streamTextRequest("openai", "STREAM_HOLD:"+mark+" "+mark)
	ctx, cancel := context.WithCancel(testContext(t))
	defer cancel()
	var callID, cursorC string
	for ev, err := range client.StreamCall(ctx, req) {
		if err != nil {
			t.Fatalf("initial stream: %v", err)
		}
		if ev.Type == "call.start" {
			start, ok := decodeEvent(t, ev).(*gearbox.StreamCallStartEvent)
			if !ok {
				t.Fatalf("decode call.start = %T", decodeEvent(t, ev))
			}
			if len(start.Resolved.Chain) == 0 || start.Resolved.Chain[0].Name != streamFormats[0].deployment {
				t.Fatalf("call.start chain = %+v, want %s", start.Resolved.Chain, streamFormats[0].deployment)
			}
			callID = start.Id.String()
		}
		if ev.Type == "block.delta" {
			cursorC = ev.ID
			break
		}
	}
	if callID == "" || cursorC == "" {
		t.Fatalf("initial stream call=%q cursor=%q", callID, cursorC)
	}

	attachCtx, cancelAttach := context.WithCancel(testContext(t))
	defer cancelAttach()
	var attachErr error
	for ev, err := range client.AttachStream(attachCtx, callID, cursorC) {
		if err != nil {
			attachErr = err
			break
		}
		if ev.Type != "call.start" || ev.ID != "" {
			t.Fatalf("first attach event = %s id %q, want unnumbered call.start", ev.Type, ev.ID)
		}
		cancelAttach()
	}
	streamErr := streamErrorOf(t, attachErr)
	if streamErr.Cursor != cursorC {
		t.Fatalf("cursor after unnumbered call.start = %q, want %q", streamErr.Cursor, cursorC)
	}

	var (
		ids      []string
		text     strings.Builder
		end      *gearbox.StreamCallEndEvent
		released bool
	)
	for ev, err := range client.AttachStream(testContext(t), callID, cursorC) {
		if err != nil {
			t.Fatalf("second attach: %v", err)
		}
		if ev.Type == "call.start" && ev.ID != "" {
			t.Fatalf("second attach call.start id = %q, want empty", ev.ID)
		}
		if ev.ID != "" {
			if !cursorAfter(ev.ID, cursorC) {
				t.Fatalf("event id %q is not strictly after cursor %q", ev.ID, cursorC)
			}
			if slices.Contains(ids, ev.ID) {
				t.Fatalf("duplicate event id %q in %v", ev.ID, ids)
			}
			ids = append(ids, ev.ID)
		}
		if ev.Type == "block.delta" {
			delta, ok := decodeEvent(t, ev).(*gearbox.StreamBlockDeltaEvent)
			if !ok {
				t.Fatalf("decode block.delta = %T", decodeEvent(t, ev))
			}
			if delta.Delta.Type == gearbox.StreamBlockDeltaEventDeltaTypeText && delta.Delta.Text != nil {
				text.WriteString(*delta.Delta.Text)
			}
		}
		if !released {
			releaseHolds(t, mark)
			released = true
		}
		if ev.Type == "call.end" {
			end, _ = decodeEvent(t, ev).(*gearbox.StreamCallEndEvent)
		}
	}
	if end == nil || end.State != gearbox.CallStateSucceeded {
		t.Fatalf("call.end = %+v, want succeeded", end)
	}
	if len(end.Attempts) != 1 {
		t.Fatalf("call.end Attempts = %d, want 1", len(end.Attempts))
	}
	assertAttempt(t, end.Attempts, 0, streamFormats[0].deployment, 0, gearbox.AttemptStateSucceeded, "")
	if text.String() != "answer" {
		t.Errorf("deltas after cursor = %q, want answer", text.String())
	}
	if len(ids) == 0 {
		t.Fatal("second attach received no numbered events")
	}
	records := stubCallsFor(t, mark)
	if len(records) != 1 {
		t.Fatalf("stub saw %d requests, want 1", len(records))
	}
	assertStubRoute(t, records[0], streamFormats[0], true)
}

func cursorAfter(a, b string) bool {
	aAttempt, aSeq, okA := parseCursor(a)
	bAttempt, bSeq, okB := parseCursor(b)
	if !okA || !okB {
		return false
	}
	return aAttempt > bAttempt || (aAttempt == bAttempt && aSeq > bSeq)
}

func parseCursor(value string) (int, int, bool) {
	left, right, found := strings.Cut(value, ".")
	if !found {
		return 0, 0, false
	}
	attempt, err1 := strconv.Atoi(left)
	seq, err2 := strconv.Atoi(right)
	return attempt, seq, err1 == nil && err2 == nil
}

type cutTransport struct {
	next http.RoundTripper
	cut  atomic.Bool
}

func (c *cutTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := c.next.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if req.Method == http.MethodPost && req.URL.Path == "/v1/calls" && c.cut.CompareAndSwap(false, true) {
		resp.Body.Close()
		return nil, errors.New("contract: cut before the first frame")
	}
	return resp, nil
}

func TestStreamRecoveryByKey(t *testing.T) {
	cutter := &cutTransport{next: newTransport(testEnv.CAFile)}
	client := streamClient(t, gearbox.WithTransport(cutter))
	mark := uniqueMarker(t)
	req := streamTextRequest("openai", mark+" recovery")
	req.Tags = &map[string]string{"contract_recovery": mark}
	var firstErr error
	for _, err := range client.StreamCall(testContext(t), req) {
		if err != nil {
			firstErr = err
			break
		}
	}
	streamErr := streamErrorOf(t, firstErr)
	if streamErr.IdempotencyKey == "" {
		t.Fatal("StreamError.IdempotencyKey is empty")
	}
	if streamErr.CallID != "" {
		t.Fatalf("StreamError.CallID = %q, want empty before any frame", streamErr.CallID)
	}
	list, err := client.ListCalls(testContext(t), gearbox.ListCallsParams{
		Tags: []string{"contract_recovery=" + mark},
	})
	if err != nil {
		t.Fatalf("ListCalls: %v", err)
	}
	if len(list.Calls) != 1 {
		t.Fatalf("tagged Calls = %d, want 1", len(list.Calls))
	}
	firstID := list.Calls[0].Id.String()

	var replayID string
	var end *gearbox.StreamCallEndEvent
	for ev, err := range client.StreamCall(testContext(t), req,
		gearbox.WithIdempotencyKey(streamErr.IdempotencyKey)) {
		if err != nil {
			t.Fatalf("replay stream: %v", err)
		}
		if ev.Type == "call.start" {
			start, ok := decodeEvent(t, ev).(*gearbox.StreamCallStartEvent)
			if !ok {
				t.Fatalf("decode call.start = %T", decodeEvent(t, ev))
			}
			replayID = start.Id.String()
		}
		if ev.Type == "call.end" {
			end, _ = decodeEvent(t, ev).(*gearbox.StreamCallEndEvent)
		}
	}
	if replayID != firstID {
		t.Fatalf("replay Call id = %s, want %s", replayID, firstID)
	}
	if end == nil || end.State != gearbox.CallStateSucceeded {
		t.Fatalf("replay call.end = %+v, want succeeded", end)
	}
	if len(end.Attempts) != 1 {
		t.Fatalf("replay call.end Attempts = %d, want 1", len(end.Attempts))
	}
	assertAttempt(t, end.Attempts, 0, streamFormats[0].deployment, 0, gearbox.AttemptStateSucceeded, "")
	records := stubCallsFor(t, mark)
	if len(records) != 1 {
		t.Fatalf("stub saw %d requests, want 1 (the replay must not re-dispatch)", len(records))
	}
	assertStubRoute(t, records[0], streamFormats[0], true)
}

func TestStreamJSONMethodsRefuseStream(t *testing.T) {
	recorder := &methodRecorder{next: newTransport(testEnv.CAFile)}
	client := streamClient(t, gearbox.WithTransport(recorder))
	delivery := gearbox.CallRequestDeliveryStream
	req := streamTextRequest("openai", "refused")
	req.Delivery = &delivery
	if _, err := client.CreateCall(testContext(t), req); !errors.Is(err, gearbox.ErrStreamDelivery) {
		t.Fatalf("CreateCall error = %v, want ErrStreamDelivery", err)
	}
	if _, err := client.Run(testContext(t), req); !errors.Is(err, gearbox.ErrStreamDelivery) {
		t.Fatalf("Run error = %v, want ErrStreamDelivery", err)
	}
	if methods := recorder.recorded(); len(methods) != 0 {
		t.Fatalf("requests sent = %v, want none", methods)
	}
}

func TestStreamDegradedRung(t *testing.T) {
	client := streamClient(t)
	mark := uniqueMarker(t)
	req := aliasRequest("contract-degraded", "hello "+mark)
	events, err := collectEvents(client.StreamCall(testContext(t), req))
	if err != nil {
		t.Fatalf("StreamCall: %v", err)
	}
	start := requireCallStart(t, events)
	if len(start.Resolved.Chain) != 2 ||
		start.Resolved.Chain[0].Name != "contract-stub-unstreamed" ||
		start.Resolved.Chain[1].Name != "contract-stream-anthropic" {
		t.Fatalf("resolved chain = %+v, want contract-stub-unstreamed then contract-stream-anthropic", start.Resolved.Chain)
	}
	end := requireCallEnd(t, events)
	if end.State != gearbox.CallStateSucceeded {
		t.Fatalf("call.end state = %s, want succeeded", end.State)
	}
	if !slices.Contains(end.Flags, gearbox.CallFlagDegradedRung) {
		t.Errorf("call.end flags = %v, want degraded_rung", end.Flags)
	}
	if len(end.Attempts) != 1 {
		t.Fatalf("Attempts = %d, want 1", len(end.Attempts))
	}
	assertAttempt(t, end.Attempts, 0, "contract-stub-unstreamed", 0, gearbox.AttemptStateSucceeded, "")
	if got := endText(t, end); got != "stub answer" {
		t.Errorf("call.end content = %q, want stub answer", got)
	}
	deltas := 0
	for _, ev := range events {
		if ev.Type != "block.delta" {
			continue
		}
		deltas++
		delta, ok := decodeEvent(t, ev).(*gearbox.StreamBlockDeltaEvent)
		if !ok {
			t.Fatalf("decode block.delta = %T", decodeEvent(t, ev))
		}
		if delta.Delta.Text == nil || *delta.Delta.Text != "stub answer" {
			t.Errorf("degraded block.delta = %+v, want the whole block", delta.Delta)
		}
	}
	if deltas != 1 {
		t.Errorf("degraded block.delta events = %d, want 1 whole block", deltas)
	}
	records := stubCallsFor(t, mark)
	if len(records) != 1 {
		t.Fatalf("stub saw %d requests, want 1", len(records))
	}
	if records[0].Route != "/v1/chat/completions" || records[0].Stream || records[0].TLS {
		t.Errorf("stub record = route %q stream %v tls %v, want non-streaming OpenAI",
			records[0].Route, records[0].Stream, records[0].TLS)
	}
}

func TestStreamBreakClosesServerConnection(t *testing.T) {
	client := streamClient(t)
	mark := uniqueMarker(t)
	t.Cleanup(func() { releaseHolds(t, mark) })
	disconnected := make(chan struct{}, 1)
	upstream := &http.Client{Transport: newTransport(testEnv.CAFile)}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read body", http.StatusBadRequest)
			return
		}
		request, err := http.NewRequestWithContext(r.Context(), r.Method,
			strings.TrimRight(testEnv.URL, "/")+r.URL.RequestURI(), bytes.NewReader(body))
		if err != nil {
			http.Error(w, "build request", http.StatusBadGateway)
			return
		}
		request.Header = r.Header.Clone()
		response, err := upstream.Do(request)
		if err != nil {
			http.Error(w, "upstream", http.StatusBadGateway)
			return
		}
		defer response.Body.Close()
		for key, values := range response.Header {
			if key == "Content-Length" {
				continue
			}
			w.Header()[key] = values
		}
		w.WriteHeader(response.StatusCode)
		flusher, _ := w.(http.Flusher)
		buf := make([]byte, 4096)
		for {
			n, readErr := response.Body.Read(buf)
			if n > 0 {
				if _, writeErr := w.Write(buf[:n]); writeErr != nil {
					select {
					case disconnected <- struct{}{}:
					default:
					}
					return
				}
				if flusher != nil {
					flusher.Flush()
				}
			}
			if readErr != nil {
				if r.Context().Err() != nil {
					select {
					case disconnected <- struct{}{}:
					default:
					}
				}
				return
			}
			select {
			case <-r.Context().Done():
				select {
				case disconnected <- struct{}{}:
				default:
				}
				return
			default:
			}
		}
	}))
	defer proxy.Close()

	proxied := mustClient(t, proxy.URL, testEnv.KeyStream,
		gearbox.WithTransport(newTransport(testEnv.CAFile)))
	req := streamTextRequest("openai", "STREAM_HOLD:"+mark+" "+mark)
	var callID string
	for ev, err := range proxied.StreamCall(testContext(t), req) {
		if err != nil {
			t.Fatalf("StreamCall: %v", err)
		}
		if ev.Type == "call.start" {
			start, ok := decodeEvent(t, ev).(*gearbox.StreamCallStartEvent)
			if !ok {
				t.Fatalf("decode call.start = %T", decodeEvent(t, ev))
			}
			callID = start.Id.String()
		}
		if ev.Type == "block.delta" {
			break
		}
	}
	select {
	case <-disconnected:
	case <-time.After(5 * time.Second):
		t.Fatal("server-side proxy did not observe the client closing the stream on break")
	}
	releaseHolds(t, mark)
	call, err := client.WaitCall(testContext(t), callID)
	if err != nil {
		t.Fatalf("WaitCall: %v", err)
	}
	if call.State != gearbox.CallStateSucceeded {
		t.Fatalf("Call state = %s, want succeeded", call.State)
	}
	if len(call.Attempts) != 1 {
		t.Fatalf("Attempts = %d, want 1", len(call.Attempts))
	}
	assertAttempt(t, call.Attempts, 0, streamFormats[0].deployment, 0, gearbox.AttemptStateSucceeded, "")
	records := stubCallsFor(t, mark)
	if len(records) != 1 {
		t.Fatalf("stub saw %d requests, want 1", len(records))
	}
	assertStubRoute(t, records[0], streamFormats[0], true)
}
