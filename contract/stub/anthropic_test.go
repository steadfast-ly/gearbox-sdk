package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type sseFrame struct {
	Event string
	Data  map[string]any
	Raw   string
}

func postAnthropic(t *testing.T, srv *httptest.Server, body string, headers map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/messages", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post messages: %v", err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func parseSSE(t *testing.T, raw []byte) []sseFrame {
	t.Helper()
	var frames []sseFrame
	for _, block := range strings.Split(string(raw), "\n\n") {
		if strings.TrimSpace(block) == "" {
			continue
		}
		var event string
		var data []string
		for _, line := range strings.Split(block, "\n") {
			switch {
			case strings.HasPrefix(line, "event: "):
				event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				data = append(data, strings.TrimPrefix(line, "data: "))
			}
		}
		payload := strings.Join(data, "\n")
		var decoded map[string]any
		if err := json.Unmarshal([]byte(payload), &decoded); err != nil {
			t.Fatalf("frame %q data is not JSON: %v (%q)", event, err, payload)
		}
		frames = append(frames, sseFrame{Event: event, Data: decoded, Raw: payload})
	}
	return frames
}

func readSSEFrame(t *testing.T, r *bufio.Reader) (sseFrame, error) {
	t.Helper()
	var event string
	var data []string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return sseFrame{}, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if event == "" && len(data) == 0 {
				continue
			}
			payload := strings.Join(data, "\n")
			var decoded map[string]any
			if err := json.Unmarshal([]byte(payload), &decoded); err != nil {
				t.Fatalf("frame %q data is not JSON: %v (%q)", event, err, payload)
			}
			return sseFrame{Event: event, Data: decoded, Raw: payload}, nil
		}
		switch {
		case strings.HasPrefix(line, "event: "):
			event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			data = append(data, strings.TrimPrefix(line, "data: "))
		}
	}
}

func readAllFrames(t *testing.T, resp *http.Response) []sseFrame {
	t.Helper()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return parseSSE(t, body)
}

func frameEventNames(frames []sseFrame) []string {
	names := make([]string, 0, len(frames))
	for _, frame := range frames {
		names = append(names, frame.Event)
	}
	return names
}

func streamedText(frames []sseFrame) string {
	var b strings.Builder
	for _, frame := range frames {
		if frame.Event != anthropicEventContentBlockDelta {
			continue
		}
		delta, _ := frame.Data["delta"].(map[string]any)
		if delta["type"] == "text_delta" {
			text, _ := delta["text"].(string)
			b.WriteString(text)
		}
	}
	return b.String()
}

func TestAnthropicStreamFramesMatchTheMessageStartToStopSequence(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	resp := postAnthropic(t, srv, `{
		"model": "contract-model",
		"stream": true,
		"messages": [{"role": "user", "content": [{"type": "text", "text": "hello"}]}]
	}`, nil)

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("Content-Type = %q, want text/event-stream", got)
	}
	frames := readAllFrames(t, resp)
	wantNames := []string{
		"message_start",
		"content_block_start",
		"content_block_delta",
		"content_block_delta",
		"content_block_stop",
		"message_delta",
		"message_stop",
	}
	gotNames := frameEventNames(frames)
	if strings.Join(gotNames, ",") != strings.Join(wantNames, ",") {
		t.Fatalf("event order = %v, want %v", gotNames, wantNames)
	}
	for i, frame := range frames {
		if typ, _ := frame.Data["type"].(string); typ != frame.Event {
			t.Errorf("frame %d event %q carries type %q, want the event name", i, frame.Event, typ)
		}
	}
	if text := streamedText(frames); text != anthropicStubText {
		t.Errorf("streamed text = %q, want %q", text, anthropicStubText)
	}
	start := frames[0].Data["message"].(map[string]any)
	usage := start["usage"].(map[string]any)
	if usage["input_tokens"] != float64(anthropicInputTokens) {
		t.Errorf("message_start usage = %v, want input_tokens %d", usage, anthropicInputTokens)
	}
	blockStart := frames[1].Data["content_block"].(map[string]any)
	if blockStart["type"] != "text" {
		t.Errorf("content_block_start block = %v, want type text", blockStart)
	}
	msgDelta := frames[5].Data
	delta := msgDelta["delta"].(map[string]any)
	if delta["stop_reason"] != "end_turn" {
		t.Errorf("message_delta stop_reason = %v, want end_turn", delta["stop_reason"])
	}
	deltaUsage := msgDelta["usage"].(map[string]any)
	if deltaUsage["input_tokens"] != float64(anthropicInputTokens) ||
		deltaUsage["output_tokens"] != float64(anthropicOutputTokens) {
		t.Errorf("message_delta usage = %v, want input %d output %d", deltaUsage, anthropicInputTokens, anthropicOutputTokens)
	}
}

func TestAnthropicJSONTwinMatchesTheStream(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	streamResp := postAnthropic(t, srv, `{
		"model": "contract-model",
		"stream": true,
		"messages": [{"role": "user", "content": [{"type": "text", "text": "hello"}]}]
	}`, nil)
	frames := readAllFrames(t, streamResp)

	jsonResp := postAnthropic(t, srv, `{
		"model": "contract-model",
		"messages": [{"role": "user", "content": [{"type": "text", "text": "hello"}]}]
	}`, nil)
	if jsonResp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", jsonResp.StatusCode)
	}
	if got := jsonResp.Header.Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", got)
	}
	var message struct {
		Type    string `json:"type"`
		Role    string `json:"role"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StopReason string `json:"stop_reason"`
		Usage      struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.NewDecoder(jsonResp.Body).Decode(&message); err != nil {
		t.Fatalf("decode message: %v", err)
	}
	if len(message.Content) != 1 || message.Content[0].Type != "text" {
		t.Fatalf("content = %+v, want one text block", message.Content)
	}
	if got := message.Content[0].Text; got != streamedText(frames) {
		t.Errorf("JSON text %q differs from streamed text %q", got, streamedText(frames))
	}
	if message.StopReason != "end_turn" {
		t.Errorf("stop_reason = %q, want end_turn", message.StopReason)
	}
	deltaUsage := frames[5].Data["usage"].(map[string]any)
	if message.Usage.InputTokens != int(deltaUsage["input_tokens"].(float64)) ||
		message.Usage.OutputTokens != int(deltaUsage["output_tokens"].(float64)) {
		t.Errorf("JSON usage %+v differs from streamed usage %v", message.Usage, deltaUsage)
	}
}

func TestAnthropicStreamToolCallSendsInputJSONDeltas(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	resp := postAnthropic(t, srv, `{
		"model": "contract-model",
		"stream": true,
		"messages": [{"role": "user", "content": [{"type": "text", "text": "STREAM_TOOL weather"}]}],
		"tools": [{
			"name": "get_weather",
			"input_schema": {
				"type": "object",
				"properties": {"city": {"type": "string"}, "days": {"type": "integer", "minimum": 2}}
			}
		}]
	}`, nil)
	frames := readAllFrames(t, resp)

	if len(frames) < 5 {
		t.Fatalf("frames = %v, want a tool stream", frameEventNames(frames))
	}
	if frames[0].Event != "message_start" || frames[1].Event != "content_block_start" {
		t.Fatalf("first frames = %v, want message_start, content_block_start", frameEventNames(frames))
	}
	block := frames[1].Data["content_block"].(map[string]any)
	if block["type"] != "tool_use" || block["name"] != "get_weather" || block["id"] == "" {
		t.Fatalf("content_block = %v, want a tool_use block naming get_weather", block)
	}
	var fragments strings.Builder
	deltas := 0
	for _, frame := range frames {
		if frame.Event != "content_block_delta" {
			continue
		}
		delta := frame.Data["delta"].(map[string]any)
		if delta["type"] != "input_json_delta" {
			t.Errorf("delta = %v, want input_json_delta", delta)
		}
		fragments.WriteString(delta["partial_json"].(string))
		deltas++
	}
	if deltas < 2 {
		t.Errorf("input_json_delta frames = %d, want argument fragments", deltas)
	}
	var input map[string]any
	if err := json.Unmarshal([]byte(fragments.String()), &input); err != nil {
		t.Fatalf("assembled partial_json %q is not JSON: %v", fragments.String(), err)
	}
	if input["city"] != "stub" || input["days"] != float64(2) {
		t.Errorf("assembled input = %v, want the schema's minimum instance", input)
	}
	last := frames[len(frames)-1]
	if last.Event != "message_stop" {
		t.Fatalf("last event = %q, want message_stop", last.Event)
	}
	var stopReason string
	for _, frame := range frames {
		if frame.Event == "message_delta" {
			stopReason = frame.Data["delta"].(map[string]any)["stop_reason"].(string)
		}
	}
	if stopReason != "tool_use" {
		t.Errorf("stop_reason = %q, want tool_use", stopReason)
	}

	jsonResp := postAnthropic(t, srv, `{
		"model": "contract-model",
		"messages": [{"role": "user", "content": [{"type": "text", "text": "STREAM_TOOL weather"}]}],
		"tools": [{"name": "get_weather", "input_schema": {"type": "object", "properties": {"city": {"type": "string"}, "days": {"type": "integer", "minimum": 2}}}}]
	}`, nil)
	var message struct {
		Content []struct {
			Type  string         `json:"type"`
			ID    string         `json:"id"`
			Name  string         `json:"name"`
			Input map[string]any `json:"input"`
		} `json:"content"`
		StopReason string `json:"stop_reason"`
	}
	if err := json.NewDecoder(jsonResp.Body).Decode(&message); err != nil {
		t.Fatalf("decode message: %v", err)
	}
	if message.StopReason != "tool_use" || len(message.Content) != 1 || message.Content[0].Type != "tool_use" {
		t.Fatalf("JSON twin = %+v, want one tool_use block", message)
	}
	if message.Content[0].ID == "" || message.Content[0].Name != "get_weather" {
		t.Errorf("JSON tool block = %+v, want a tool_use id and name get_weather", message.Content[0])
	}
	if message.Content[0].Input["city"] != "stub" || message.Content[0].Input["days"] != float64(2) {
		t.Errorf("JSON tool input = %v, want the schema's minimum instance", message.Content[0].Input)
	}
}

func TestAnthropicToolResultTurnAnswersText(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	first := readAllFrames(t, postAnthropic(t, srv, `{
		"model": "contract-model",
		"stream": true,
		"messages": [{"role": "user", "content": [{"type": "text", "text": "STREAM_TOOL weather"}]}],
		"tools": [{"name": "get_weather", "input_schema": {"type": "object", "properties": {"city": {"type": "string"}}}}]
	}`, nil))
	var toolID string
	for _, frame := range first {
		if frame.Event != anthropicEventContentBlockStart {
			continue
		}
		block := frame.Data["content_block"].(map[string]any)
		if block["type"] == "tool_use" {
			toolID, _ = block["id"].(string)
		}
	}
	if toolID == "" {
		t.Fatalf("first turn frames = %v, want a tool_use block", frameEventNames(first))
	}

	second := readAllFrames(t, postAnthropic(t, srv, `{
		"model": "contract-model",
		"stream": true,
		"messages": [
			{"role": "user", "content": [{"type": "text", "text": "STREAM_TOOL weather"}]},
			{"role": "assistant", "content": [{"type": "tool_use", "id": "`+toolID+`", "name": "get_weather", "input": {"city": "stub"}}]},
			{"role": "user", "content": [{"type": "tool_result", "tool_use_id": "`+toolID+`", "content": "sunny"}]}
		],
		"tools": [{"name": "get_weather", "input_schema": {"type": "object", "properties": {"city": {"type": "string"}}}}]
	}`, nil))
	if got := streamedText(second); got != anthropicStubText {
		t.Errorf("tool-result turn text = %q, want %q", got, anthropicStubText)
	}
	for _, frame := range second {
		if frame.Event != anthropicEventContentBlockStart {
			continue
		}
		block := frame.Data["content_block"].(map[string]any)
		if block["type"] == "tool_use" {
			t.Fatalf("tool-result turn started another tool_use: %v", block)
		}
	}
	var stopReason string
	for _, frame := range second {
		if frame.Event == anthropicEventMessageDelta {
			stopReason = frame.Data["delta"].(map[string]any)["stop_reason"].(string)
		}
	}
	if stopReason != "end_turn" {
		t.Errorf("stop_reason = %q, want end_turn", stopReason)
	}
}

func TestAnthropicToolRoundTripRecordsIDsAndResult(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	first := postAnthropic(t, srv, `{
		"model": "contract-model",
		"messages": [{"role": "user", "content": "STREAM_TOOL weather"}],
		"tools": [{"name": "get_weather", "input_schema": {"type": "object"}}]
	}`, nil)
	var message struct {
		Content []struct {
			Type string `json:"type"`
			ID   string `json:"id"`
		} `json:"content"`
	}
	if err := json.NewDecoder(first.Body).Decode(&message); err != nil {
		t.Fatalf("decode first message: %v", err)
	}
	if len(message.Content) != 1 || message.Content[0].Type != "tool_use" || message.Content[0].ID == "" {
		t.Fatalf("first message content = %+v, want one tool_use block with an id", message.Content)
	}
	issued := message.Content[0].ID

	postAnthropic(t, srv, `{
		"model": "contract-model",
		"messages": [
			{"role": "user", "content": "STREAM_TOOL weather"},
			{"role": "assistant", "content": [{"type": "tool_use", "id": "`+issued+`", "name": "get_weather", "input": {}}]},
			{"role": "user", "content": [{"type": "tool_result", "tool_use_id": "`+issued+`", "content": "sunny-in-stub"}]}
		],
		"tools": [{"name": "get_weather", "input_schema": {"type": "object"}}]
	}`, nil)

	resp, err := http.Get(srv.URL + "/calls")
	if err != nil {
		t.Fatalf("get calls: %v", err)
	}
	raw, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read calls: %v", err)
	}
	if !strings.Contains(string(raw), `"media":[]`) {
		t.Errorf("/calls body = %s, want an empty media list", raw)
	}
	var body struct {
		Calls []record `json:"calls"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode calls: %v", err)
	}
	if len(body.Calls) != 2 {
		t.Fatalf("calls = %d, want 2", len(body.Calls))
	}
	if len(body.Calls[0].IssuedToolCallIDs) != 1 || body.Calls[0].IssuedToolCallIDs[0] != issued {
		t.Errorf("issued ids = %v, want [%s]", body.Calls[0].IssuedToolCallIDs, issued)
	}
	second := body.Calls[1]
	if second.FinalRole != "user" || second.LastUserText != "STREAM_TOOL weather" {
		t.Errorf("record = %+v, want final_role user and the earlier prompt as last_user_text", second)
	}
	if len(second.AssistantToolCallIDs) != 1 || second.AssistantToolCallIDs[0] != issued {
		t.Errorf("assistant ids = %v, want [%s]", second.AssistantToolCallIDs, issued)
	}
	if second.ToolCallID != issued {
		t.Errorf("tool_call_id = %q, want %s", second.ToolCallID, issued)
	}
	if second.ToolResult != "sunny-in-stub" {
		t.Errorf("tool_result = %q, want the tool's return", second.ToolResult)
	}
	if second.Media == nil {
		t.Error("media decoded to null, want an empty list")
	}
	if second.Reply != "text" {
		t.Errorf("reply = %q, want text", second.Reply)
	}
}

func TestAnthropicStreamFaultMarkersFireOncePerID(t *testing.T) {
	t.Run("STREAM_ERROR", func(t *testing.T) {
		srv := stubServer(t, time.Millisecond)
		body := `{"model":"m","stream":true,"messages":[{"role":"user","content":"STREAM_ERROR:err-id-1"}]}`
		resp := postAnthropic(t, srv, body, nil)
		if resp.Header.Get("X-Should-Retry") != "" || resp.Header.Get("Retry-After") != "" {
			t.Fatalf("fault response carries retry headers: %v", resp.Header)
		}
		frames := readAllFrames(t, resp)
		if frames[len(frames)-1].Event != "error" {
			t.Fatalf("last event = %q, want error; frames %v", frames[len(frames)-1].Event, frameEventNames(frames))
		}
		sawDelta := false
		for _, frame := range frames[:len(frames)-1] {
			if frame.Event == "content_block_delta" {
				sawDelta = true
			}
		}
		if !sawDelta {
			t.Fatal("error arrived before any content_block_delta")
		}
		errBody := frames[len(frames)-1].Data["error"].(map[string]any)
		if errBody["type"] != "overloaded_error" {
			t.Errorf("error type = %v, want overloaded_error", errBody["type"])
		}

		second := readAllFrames(t, postAnthropic(t, srv, body, nil))
		if got := streamedText(second); got != anthropicStubText {
			t.Errorf("second request text = %q, want %q", got, anthropicStubText)
		}
		if second[len(second)-1].Event != "message_stop" {
			t.Errorf("second request last event = %q, want message_stop", second[len(second)-1].Event)
		}
	})

	t.Run("STREAM_CUT", func(t *testing.T) {
		srv := stubServer(t, time.Millisecond)
		body := `{"model":"m","stream":true,"messages":[{"role":"user","content":"STREAM_CUT:cut-id-1"}]}`
		frames := readAllFrames(t, postAnthropic(t, srv, body, nil))
		if len(frames) != 3 || frames[2].Event != "content_block_delta" {
			t.Fatalf("cut frames = %v, want message_start, content_block_start, content_block_delta", frameEventNames(frames))
		}
		for _, frame := range frames {
			if frame.Event == "message_stop" || frame.Event == "message_delta" || frame.Event == "error" {
				t.Fatalf("cut stream carried %q, want a truncated stream", frame.Event)
			}
		}
		second := readAllFrames(t, postAnthropic(t, srv, body, nil))
		if got := streamedText(second); got != anthropicStubText {
			t.Errorf("second request text = %q, want %q", got, anthropicStubText)
		}
		if second[len(second)-1].Event != "message_stop" {
			t.Errorf("second request last event = %q, want message_stop", second[len(second)-1].Event)
		}
	})

	t.Run("STREAM_HOLD", func(t *testing.T) {
		s := newServer(time.Millisecond)
		t.Cleanup(func() { s.release("hold-id-1") })
		srv := httptest.NewServer(s.handler())
		t.Cleanup(srv.Close)

		body := `{"model":"m","stream":true,"messages":[{"role":"user","content":"STREAM_HOLD:hold-id-1"}]}`
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/messages", strings.NewReader(body))
		if err != nil {
			t.Fatalf("build request: %v", err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("post messages: %v", err)
		}
		defer resp.Body.Close()
		reader := bufio.NewReader(resp.Body)
		var frames []sseFrame
		for {
			frame, err := readSSEFrame(t, reader)
			if err != nil {
				t.Fatalf("read before hold: %v", err)
			}
			frames = append(frames, frame)
			if frame.Event == "content_block_delta" {
				break
			}
		}
		type result struct {
			frame sseFrame
			err   error
		}
		next := make(chan result, 1)
		go func() {
			frame, err := readSSEFrame(t, reader)
			next <- result{frame: frame, err: err}
		}()
		select {
		case got := <-next:
			t.Fatalf("held stream produced another frame %q before release (err=%v)", got.frame.Event, got.err)
		case <-time.After(100 * time.Millisecond):
		}
		postRelease(t, srv, "hold-id-1")
		select {
		case got := <-next:
			if got.err != nil {
				t.Fatalf("read after release: %v", got.err)
			}
			frames = append(frames, got.frame)
		case <-time.After(5 * time.Second):
			t.Fatal("held stream did not resume after release")
		}
		rest, err := io.ReadAll(reader)
		if err != nil {
			t.Fatalf("read rest: %v", err)
		}
		frames = append(frames, parseSSE(t, rest)...)
		if got := streamedText(frames); got != anthropicStubText {
			t.Errorf("held stream text = %q, want %q", got, anthropicStubText)
		}
		if frames[len(frames)-1].Event != "message_stop" {
			t.Errorf("held stream last event = %q, want message_stop", frames[len(frames)-1].Event)
		}

		second := readAllFrames(t, postAnthropic(t, srv, body, nil))
		if second[len(second)-1].Event != "message_stop" {
			t.Errorf("second request last event = %q, want message_stop", second[len(second)-1].Event)
		}
	})
}

func TestAnthropicStreamHoldReturnsOnContextCancel(t *testing.T) {
	s := newServer(time.Millisecond)
	handlerDone := make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.handler().ServeHTTP(w, r)
		if r.URL.Path == "/v1/messages" {
			once.Do(func() { close(handlerDone) })
		}
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithCancel(t.Context())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/messages",
		strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"STREAM_HOLD:cancel-id-1"}]}`))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post messages: %v", err)
	}
	reader := bufio.NewReader(resp.Body)
	for {
		frame, err := readSSEFrame(t, reader)
		if err != nil {
			t.Fatalf("read before cancel: %v", err)
		}
		if frame.Event == "content_block_delta" {
			break
		}
	}
	cancel()
	_ = resp.Body.Close()
	select {
	case <-handlerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("STREAM_HOLD handler did not return when the request context was cancelled")
	}
}

func TestAnthropicStreamPauseDelaysTheNextDelta(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	resp := postAnthropic(t, srv, `{"model":"m","stream":true,"messages":[{"role":"user","content":"STREAM_PAUSE_80"}]}`, nil)
	reader := bufio.NewReader(resp.Body)
	var firstDelta, secondDelta time.Time
	for {
		frame, err := readSSEFrame(t, reader)
		if err != nil {
			t.Fatalf("read stream: %v", err)
		}
		if frame.Event == "content_block_delta" {
			if firstDelta.IsZero() {
				firstDelta = time.Now()
			} else {
				secondDelta = time.Now()
				break
			}
		}
	}
	if gap := secondDelta.Sub(firstDelta); gap < 60*time.Millisecond {
		t.Errorf("gap between deltas = %s, want the STREAM_PAUSE delay", gap)
	}
}

func TestAnthropicStreamSilenceSendsOnlyPingsBeforeContent(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	start := time.Now()
	resp := postAnthropic(t, srv, `{"model":"m","stream":true,"messages":[{"role":"user","content":"STREAM_SILENCE_1"}]}`, nil)
	reader := bufio.NewReader(resp.Body)
	pings := 0
	var firstContent time.Time
	for {
		frame, err := readSSEFrame(t, reader)
		if err != nil {
			t.Fatalf("read stream: %v", err)
		}
		if frame.Event == "ping" {
			pings++
			continue
		}
		if frame.Event == "message_start" {
			firstContent = time.Now()
			break
		}
		t.Fatalf("frame %q arrived before the silent stretch ended", frame.Event)
	}
	if pings == 0 {
		t.Error("STREAM_SILENCE sent no keepalive pings")
	}
	if elapsed := firstContent.Sub(start); elapsed < 900*time.Millisecond {
		t.Errorf("content began after %s, want the STREAM_SILENCE stretch", elapsed)
	}
	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read rest: %v", err)
	}
	frames := append([]sseFrame{{Event: "message_start"}}, parseSSE(t, rest)...)
	if frames[len(frames)-1].Event != "message_stop" {
		t.Errorf("last event = %q, want message_stop", frames[len(frames)-1].Event)
	}
}

func TestCallsRecordsStreamVersusSync(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	postAnthropic(t, srv, `{"model":"contract-model","stream":true,"messages":[{"role":"user","content":"streamed hello"}]}`,
		map[string]string{"X-Api-Key": "anthropic-secret"})
	postAnthropic(t, srv, `{"model":"contract-model","messages":[{"role":"user","content":"sync hello"}]}`,
		map[string]string{"X-Api-Key": "anthropic-secret"})
	postChat(t, srv, `{"model":"contract-model","messages":[{"role":"user","content":"openai hello"}]}`, nil)

	calls := callsFrom(t, srv)
	if len(calls) != 3 {
		t.Fatalf("calls = %d, want 3", len(calls))
	}
	if calls[0].Route != "/v1/messages" || !calls[0].Stream || calls[0].Reply != "text" {
		t.Errorf("stream record = %+v, want route /v1/messages, stream true, text reply", calls[0])
	}
	if calls[1].Route != "/v1/messages" || calls[1].Stream || calls[1].Reply != "text" {
		t.Errorf("sync record = %+v, want route /v1/messages, stream false, text reply", calls[1])
	}
	if calls[2].Route != "/v1/chat/completions" || calls[2].Stream {
		t.Errorf("openai record = %+v, want route /v1/chat/completions, stream false", calls[2])
	}
	wantDigest := sha256Hex("anthropic-secret")
	if calls[0].APIKeySHA256 != wantDigest {
		t.Errorf("api_key_sha256 = %q, want the X-Api-Key digest", calls[0].APIKeySHA256)
	}
	if calls[0].LastUserText != "streamed hello" || calls[0].Model != "contract-model" {
		t.Errorf("stream record = %+v, want the request's model and text", calls[0])
	}
}
