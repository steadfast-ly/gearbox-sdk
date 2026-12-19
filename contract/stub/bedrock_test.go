package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"hash/crc32"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

type bedrockFrame struct {
	MessageType   string
	EventType     string
	ExceptionType string
	ContentType   string
	Payload       []byte
	Data          map[string]any
}

func (f bedrockFrame) name() string {
	if f.ExceptionType != "" {
		return f.ExceptionType
	}
	return f.EventType
}

// readBedrockFrame decodes one AWS event-stream frame independently of the
// stub's encoder, checking both CRCs and every header's value type.
func readBedrockFrame(r io.Reader) (bedrockFrame, error) {
	var prelude [12]byte
	if _, err := io.ReadFull(r, prelude[:]); err != nil {
		return bedrockFrame{}, err
	}
	total := binary.BigEndian.Uint32(prelude[0:4])
	headersLen := binary.BigEndian.Uint32(prelude[4:8])
	preludeCRC := binary.BigEndian.Uint32(prelude[8:12])
	if got := crc32.ChecksumIEEE(prelude[:8]); got != preludeCRC {
		return bedrockFrame{}, fmt.Errorf("prelude CRC = %08x, want %08x", got, preludeCRC)
	}
	if total < 16 || total > 1<<20 {
		return bedrockFrame{}, fmt.Errorf("frame total length %d is out of range", total)
	}
	if 12+headersLen > total-4 {
		return bedrockFrame{}, fmt.Errorf("headers length %d exceeds frame length %d", headersLen, total)
	}
	rest := make([]byte, total-12)
	if _, err := io.ReadFull(r, rest); err != nil {
		return bedrockFrame{}, err
	}
	full := make([]byte, 0, total)
	full = append(full, prelude[:]...)
	full = append(full, rest...)
	messageCRC := binary.BigEndian.Uint32(full[total-4:])
	if got := crc32.ChecksumIEEE(full[:total-4]); got != messageCRC {
		return bedrockFrame{}, fmt.Errorf("message CRC = %08x, want %08x", got, messageCRC)
	}

	frame := bedrockFrame{Payload: full[12+headersLen : total-4]}
	headers := full[12 : 12+headersLen]
	for len(headers) > 0 {
		nameLen := int(headers[0])
		headers = headers[1:]
		if len(headers) < nameLen+1 {
			return bedrockFrame{}, fmt.Errorf("truncated header name")
		}
		name := string(headers[:nameLen])
		headers = headers[nameLen:]
		valueType := headers[0]
		headers = headers[1:]
		if valueType != 7 {
			return bedrockFrame{}, fmt.Errorf("header %q value type = %d, want string (7)", name, valueType)
		}
		if len(headers) < 2 {
			return bedrockFrame{}, fmt.Errorf("header %q has no value length", name)
		}
		valueLen := int(binary.BigEndian.Uint16(headers[:2]))
		headers = headers[2:]
		if len(headers) < valueLen {
			return bedrockFrame{}, fmt.Errorf("header %q value is truncated", name)
		}
		value := string(headers[:valueLen])
		headers = headers[valueLen:]
		switch name {
		case ":message-type":
			frame.MessageType = value
		case ":event-type":
			frame.EventType = value
		case ":exception-type":
			frame.ExceptionType = value
		case ":content-type":
			frame.ContentType = value
		default:
			return bedrockFrame{}, fmt.Errorf("unexpected header %q", name)
		}
	}
	if frame.MessageType != bedrockEventType && frame.MessageType != bedrockExceptionType {
		return bedrockFrame{}, fmt.Errorf("message-type = %q, want event or exception", frame.MessageType)
	}
	if frame.ContentType != "application/json" {
		return bedrockFrame{}, fmt.Errorf("content-type = %q, want application/json", frame.ContentType)
	}
	if frame.MessageType == bedrockEventType {
		if frame.EventType == "" || frame.ExceptionType != "" {
			return bedrockFrame{}, fmt.Errorf("event frame headers = event %q, exception %q", frame.EventType, frame.ExceptionType)
		}
	} else if frame.ExceptionType == "" || frame.EventType != "" {
		return bedrockFrame{}, fmt.Errorf("exception frame headers = event %q, exception %q", frame.EventType, frame.ExceptionType)
	}
	if len(frame.Payload) > 0 {
		if err := json.Unmarshal(frame.Payload, &frame.Data); err != nil {
			return bedrockFrame{}, fmt.Errorf("frame %s payload is not JSON: %w (%q)", frame.name(), err, frame.Payload)
		}
	}
	return frame, nil
}

func parseBedrockFrames(t *testing.T, raw []byte) []bedrockFrame {
	t.Helper()
	reader := bytes.NewReader(raw)
	var frames []bedrockFrame
	for {
		frame, err := readBedrockFrame(reader)
		if err == io.EOF {
			return frames
		}
		if err != nil {
			t.Fatalf("decode frame %d: %v", len(frames), err)
		}
		frames = append(frames, frame)
	}
}

func readAllBedrockFrames(t *testing.T, resp *http.Response) []bedrockFrame {
	t.Helper()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return parseBedrockFrames(t, raw)
}

func bedrockFrameNames(frames []bedrockFrame) []string {
	names := make([]string, 0, len(frames))
	for _, frame := range frames {
		names = append(names, frame.name())
	}
	return names
}

func bedrockStreamedText(frames []bedrockFrame) string {
	var b strings.Builder
	for _, frame := range frames {
		if frame.EventType != bedrockEventContentBlockDelta {
			continue
		}
		delta, _ := frame.Data["delta"].(map[string]any)
		text, _ := delta["text"].(string)
		b.WriteString(text)
	}
	return b.String()
}

func postBedrock(t *testing.T, srv *httptest.Server, path, body string, headers map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post %s: %v", path, err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestBedrockStreamFramesMatchTheConverseSequence(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	resp := postBedrock(t, srv, "/model/contract-model/converse-stream", `{
		"messages": [{"role": "user", "content": [{"text": "hello"}]}]
	}`, nil)

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); got != bedrockContentType {
		t.Fatalf("Content-Type = %q, want %s", got, bedrockContentType)
	}
	frames := readAllBedrockFrames(t, resp)
	wantNames := []string{
		"messageStart",
		"contentBlockDelta",
		"contentBlockDelta",
		"contentBlockStop",
		"messageStop",
		"metadata",
	}
	if got := strings.Join(bedrockFrameNames(frames), ","); got != strings.Join(wantNames, ",") {
		t.Fatalf("event order = %v, want %v", bedrockFrameNames(frames), wantNames)
	}
	for i, frame := range frames {
		if frame.MessageType != "event" || frame.ContentType != "application/json" {
			t.Errorf("frame %d headers = %q/%q/%q, want event and application/json",
				i, frame.MessageType, frame.EventType, frame.ContentType)
		}
		if frame.EventType != wantNames[i] {
			t.Errorf("frame %d event-type = %q, want %q", i, frame.EventType, wantNames[i])
		}
	}
	if frames[0].Data["role"] != "assistant" {
		t.Errorf("messageStart payload = %v, want role assistant", frames[0].Data)
	}
	if got := bedrockStreamedText(frames); got != bedrockStubText {
		t.Errorf("streamed text = %q, want %q", got, bedrockStubText)
	}
	if frames[3].Data["contentBlockIndex"] != float64(0) {
		t.Errorf("contentBlockStop = %v, want index 0", frames[3].Data)
	}
	if frames[4].Data["stopReason"] != "end_turn" {
		t.Errorf("messageStop stopReason = %v, want end_turn", frames[4].Data["stopReason"])
	}
	usage := frames[5].Data["usage"].(map[string]any)
	if usage["inputTokens"] != float64(bedrockInputTokens) ||
		usage["outputTokens"] != float64(bedrockOutputTokens) ||
		usage["totalTokens"] != float64(bedrockInputTokens+bedrockOutputTokens) {
		t.Errorf("metadata usage = %v, want input %d output %d total %d",
			usage, bedrockInputTokens, bedrockOutputTokens, bedrockInputTokens+bedrockOutputTokens)
	}
	metrics, ok := frames[5].Data["metrics"].(map[string]any)
	if !ok {
		t.Fatalf("metadata metrics = %v, want an object carrying latencyMs", frames[5].Data["metrics"])
	}
	latency, ok := metrics["latencyMs"].(float64)
	if !ok || latency < 0 {
		t.Errorf("metadata metrics.latencyMs = %v, want a non-negative number", metrics["latencyMs"])
	}

	calls := callsFrom(t, srv)
	if len(calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(calls))
	}
	rec := calls[0]
	if rec.Route != "/model/contract-model/converse-stream" || !rec.Stream || rec.Model != "contract-model" {
		t.Errorf("record = %+v, want the stream route and model", rec)
	}
	if rec.LastUserText != "hello" || rec.FinalRole != "user" || rec.Reply != "text" || rec.TLS {
		t.Errorf("record = %+v, want hello/user/text over plain HTTP", rec)
	}
}

func TestBedrockJSONTwinMatchesTheStream(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	streamResp := postBedrock(t, srv, "/model/contract-model/converse-stream", `{
		"messages": [{"role": "user", "content": [{"text": "hello"}]}]
	}`, nil)
	frames := readAllBedrockFrames(t, streamResp)

	jsonResp := postBedrock(t, srv, "/model/contract-model/converse", `{
		"messages": [{"role": "user", "content": [{"text": "hello"}]}]
	}`, nil)
	if jsonResp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", jsonResp.StatusCode)
	}
	if got := jsonResp.Header.Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", got)
	}
	var body struct {
		Output struct {
			Message struct {
				Role    string `json:"role"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"message"`
		} `json:"output"`
		StopReason string `json:"stopReason"`
		Usage      struct {
			InputTokens  int `json:"inputTokens"`
			OutputTokens int `json:"outputTokens"`
			TotalTokens  int `json:"totalTokens"`
		} `json:"usage"`
	}
	if err := json.NewDecoder(jsonResp.Body).Decode(&body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if body.Output.Message.Role != "assistant" || len(body.Output.Message.Content) != 1 {
		t.Fatalf("output message = %+v, want one assistant text block", body.Output.Message)
	}
	if got := body.Output.Message.Content[0].Text; got != bedrockStreamedText(frames) {
		t.Errorf("JSON text %q differs from streamed text %q", got, bedrockStreamedText(frames))
	}
	if body.StopReason != "end_turn" {
		t.Errorf("stopReason = %q, want end_turn", body.StopReason)
	}
	usage := frames[len(frames)-1].Data["usage"].(map[string]any)
	if body.Usage.InputTokens != int(usage["inputTokens"].(float64)) ||
		body.Usage.OutputTokens != int(usage["outputTokens"].(float64)) ||
		body.Usage.TotalTokens != int(usage["totalTokens"].(float64)) {
		t.Errorf("JSON usage %+v differs from streamed usage %v", body.Usage, usage)
	}
	calls := callsFrom(t, srv)
	if len(calls) != 2 {
		t.Fatalf("calls = %d, want 2", len(calls))
	}
	if calls[1].Route != "/model/contract-model/converse" || calls[1].Stream {
		t.Errorf("sync record = %+v, want the converse route, stream false", calls[1])
	}
}

func TestBedrockStreamToolCallSendsToolUseInputFragments(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	resp := postBedrock(t, srv, "/model/contract-model/converse-stream", `{
		"messages": [{"role": "user", "content": [{"text": "STREAM_TOOL weather"}]}],
		"toolConfig": {"tools": [{"toolSpec": {
			"name": "get_weather",
			"inputSchema": {"json": {
				"type": "object",
				"properties": {"city": {"type": "string"}, "days": {"type": "integer", "minimum": 2}}
			}}
		}}]}
	}`, nil)
	frames := readAllBedrockFrames(t, resp)

	if len(frames) < 6 {
		t.Fatalf("frames = %v, want a tool stream", bedrockFrameNames(frames))
	}
	if frames[0].EventType != "messageStart" || frames[1].EventType != "contentBlockStart" {
		t.Fatalf("first frames = %v, want messageStart, contentBlockStart", bedrockFrameNames(frames))
	}
	start := frames[1].Data["start"].(map[string]any)
	toolUse := start["toolUse"].(map[string]any)
	if toolUse["name"] != "get_weather" || toolUse["toolUseId"] == "" {
		t.Fatalf("contentBlockStart = %v, want a toolUse block naming get_weather", start)
	}
	var fragments strings.Builder
	deltas := 0
	for _, frame := range frames {
		if frame.EventType != "contentBlockDelta" {
			continue
		}
		delta := frame.Data["delta"].(map[string]any)
		use, ok := delta["toolUse"].(map[string]any)
		if !ok {
			t.Errorf("delta = %v, want toolUse input", delta)
			continue
		}
		fragments.WriteString(use["input"].(string))
		deltas++
	}
	if deltas < 2 {
		t.Errorf("toolUse input delta frames = %d, want argument fragments", deltas)
	}
	var input map[string]any
	if err := json.Unmarshal([]byte(fragments.String()), &input); err != nil {
		t.Fatalf("assembled input %q is not JSON: %v", fragments.String(), err)
	}
	if input["city"] != "stub" || input["days"] != float64(2) {
		t.Errorf("assembled input = %v, want the schema's minimum instance", input)
	}
	var stopReason string
	for _, frame := range frames {
		if frame.EventType == "messageStop" {
			stopReason, _ = frame.Data["stopReason"].(string)
		}
	}
	if stopReason != "tool_use" {
		t.Errorf("stopReason = %q, want tool_use", stopReason)
	}

	jsonResp := postBedrock(t, srv, "/model/contract-model/converse", `{
		"messages": [{"role": "user", "content": [{"text": "STREAM_TOOL weather"}]}],
		"toolConfig": {"tools": [{"toolSpec": {
			"name": "get_weather",
			"inputSchema": {"json": {
				"type": "object",
				"properties": {"city": {"type": "string"}, "days": {"type": "integer", "minimum": 2}}
			}}
		}}]}
	}`, nil)
	var body struct {
		Output struct {
			Message struct {
				Content []struct {
					ToolUse *struct {
						ToolUseID string         `json:"toolUseId"`
						Name      string         `json:"name"`
						Input     map[string]any `json:"input"`
					} `json:"toolUse"`
				} `json:"content"`
			} `json:"message"`
		} `json:"output"`
		StopReason string `json:"stopReason"`
	}
	if err := json.NewDecoder(jsonResp.Body).Decode(&body); err != nil {
		t.Fatalf("decode JSON twin: %v", err)
	}
	if body.StopReason != "tool_use" || len(body.Output.Message.Content) != 1 || body.Output.Message.Content[0].ToolUse == nil {
		t.Fatalf("JSON twin = %+v, want one toolUse block", body)
	}
	twin := body.Output.Message.Content[0].ToolUse
	if twin.Name != "get_weather" || twin.ToolUseID == "" {
		t.Errorf("JSON toolUse = %+v, want id and name get_weather", twin)
	}
	if twin.Input["city"] != "stub" || twin.Input["days"] != float64(2) {
		t.Errorf("JSON tool input = %v, want the schema's minimum instance", twin.Input)
	}
}

func TestBedrockToolRoundTripRecordsIDsAndResult(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	first := postBedrock(t, srv, "/model/contract-model/converse", `{
		"messages": [{"role": "user", "content": [{"text": "STREAM_TOOL weather"}]}],
		"toolConfig": {"tools": [{"toolSpec": {"name": "get_weather", "inputSchema": {"json": {"type": "object"}}}}]}
	}`, nil)
	var response struct {
		Output struct {
			Message struct {
				Content []struct {
					ToolUse *struct {
						ToolUseID string `json:"toolUseId"`
					} `json:"toolUse"`
				} `json:"content"`
			} `json:"message"`
		} `json:"output"`
	}
	if err := json.NewDecoder(first.Body).Decode(&response); err != nil {
		t.Fatalf("decode first response: %v", err)
	}
	if len(response.Output.Message.Content) != 1 || response.Output.Message.Content[0].ToolUse == nil {
		t.Fatalf("first content = %+v, want one toolUse block", response.Output.Message.Content)
	}
	issued := response.Output.Message.Content[0].ToolUse.ToolUseID

	postBedrock(t, srv, "/model/contract-model/converse", `{
		"messages": [
			{"role": "user", "content": [{"text": "STREAM_TOOL weather"}]},
			{"role": "assistant", "content": [{"toolUse": {"toolUseId": "`+issued+`", "name": "get_weather", "input": {}}}]},
			{"role": "user", "content": [{"toolResult": {"toolUseId": "`+issued+`", "content": [{"text": "sunny-in-stub"}]}}]}
		],
		"toolConfig": {"tools": [{"toolSpec": {"name": "get_weather", "inputSchema": {"json": {"type": "object"}}}}]}
	}`, nil)

	calls := callsFrom(t, srv)
	if len(calls) != 2 {
		t.Fatalf("calls = %d, want 2", len(calls))
	}
	if len(calls[0].IssuedToolCallIDs) != 1 || calls[0].IssuedToolCallIDs[0] != issued {
		t.Errorf("issued ids = %v, want [%s]", calls[0].IssuedToolCallIDs, issued)
	}
	second := calls[1]
	if second.FinalRole != "user" || second.LastUserText != "STREAM_TOOL weather" {
		t.Errorf("record = %+v, want final_role user and the earlier prompt as last_user_text", second)
	}
	if len(second.AssistantToolCallIDs) != 1 || second.AssistantToolCallIDs[0] != issued {
		t.Errorf("assistant ids = %v, want [%s]", second.AssistantToolCallIDs, issued)
	}
	if second.ToolCallID != issued || second.ToolResult != "sunny-in-stub" {
		t.Errorf("tool round trip = %q/%q, want %s/sunny-in-stub", second.ToolCallID, second.ToolResult, issued)
	}
	if second.Reply != "text" {
		t.Errorf("reply = %q, want text on a tool-result turn", second.Reply)
	}
	if second.Media == nil {
		t.Error("media decoded to null, want an empty list")
	}
}

func TestBedrockRecordsMediaDescriptors(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	png := []byte("\x89PNG\r\n\x1a\nstub-png")
	pdf := []byte("%PDF-1.7\nstub-pdf\n")
	pngB64 := base64.StdEncoding.EncodeToString(png)
	pdfB64 := base64.StdEncoding.EncodeToString(pdf)
	postBedrock(t, srv, "/model/contract-model/converse", fmt.Sprintf(`{
		"messages": [{"role": "user", "content": [
			{"text": "describe these"},
			{"image": {"format": "png", "source": {"bytes": %q}}},
			{"document": {"format": "pdf", "name": "document-1", "source": {"bytes": %q}}}
		]}]
	}`, pngB64, pdfB64), nil)

	calls := callsFrom(t, srv)
	if len(calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(calls))
	}
	media := calls[0].Media
	if len(media) != 2 {
		t.Fatalf("media = %+v, want image and document", media)
	}
	check := func(got mediaDescriptor, kind, mediaType string, raw []byte) {
		t.Helper()
		sum := sha256.Sum256(raw)
		if got.Kind != kind || got.MediaType != mediaType || got.Size != len(raw) || got.SHA256 != hex.EncodeToString(sum[:]) {
			t.Errorf("descriptor = %+v, want %s/%s size %d sha %x", got, kind, mediaType, len(raw), sum)
		}
	}
	check(media[0], "image", "image/png", png)
	check(media[1], "document", "application/pdf", pdf)
}

func TestBedrockStreamFaultMarkersFireOncePerID(t *testing.T) {
	t.Run("STREAM_ERROR", func(t *testing.T) {
		srv := stubServer(t, time.Millisecond)
		body := `{"messages":[{"role":"user","content":[{"text":"STREAM_ERROR:err-id-1"}]}]}`
		resp := postBedrock(t, srv, "/model/contract-model/converse-stream", body, nil)
		if resp.Header.Get("X-Should-Retry") != "" || resp.Header.Get("Retry-After") != "" {
			t.Fatalf("fault response carries retry headers: %v", resp.Header)
		}
		frames := readAllBedrockFrames(t, resp)
		if len(frames) == 0 || frames[len(frames)-1].name() != "throttlingException" {
			t.Fatalf("last frame = %v, want throttlingException; frames %v", bedrockFrameNames(frames), bedrockFrameNames(frames))
		}
		last := frames[len(frames)-1]
		if last.MessageType != "exception" || last.ExceptionType != "throttlingException" {
			t.Errorf("exception frame headers = %+v, want exception/throttlingException", last)
		}
		if last.Data["message"] == "" {
			t.Errorf("exception payload = %v, want a message", last.Data)
		}
		sawDelta := false
		for _, frame := range frames[:len(frames)-1] {
			if frame.EventType == "contentBlockDelta" {
				sawDelta = true
			}
		}
		if !sawDelta {
			t.Fatal("throttlingException arrived before any contentBlockDelta")
		}

		second := readAllBedrockFrames(t, postBedrock(t, srv, "/model/contract-model/converse-stream", body, nil))
		if got := bedrockStreamedText(second); got != bedrockStubText {
			t.Errorf("second request text = %q, want %q", got, bedrockStubText)
		}
		if second[len(second)-1].EventType != "metadata" {
			t.Errorf("second request last event = %q, want metadata", second[len(second)-1].name())
		}
	})

	t.Run("STREAM_CUT", func(t *testing.T) {
		srv := stubServer(t, time.Millisecond)
		body := `{"messages":[{"role":"user","content":[{"text":"STREAM_CUT:cut-id-1"}]}]}`
		frames := readAllBedrockFrames(t, postBedrock(t, srv, "/model/contract-model/converse-stream", body, nil))
		if len(frames) != 2 || frames[1].EventType != "contentBlockDelta" {
			t.Fatalf("cut frames = %v, want messageStart, contentBlockDelta", bedrockFrameNames(frames))
		}
		second := readAllBedrockFrames(t, postBedrock(t, srv, "/model/contract-model/converse-stream", body, nil))
		if got := bedrockStreamedText(second); got != bedrockStubText {
			t.Errorf("second request text = %q, want %q", got, bedrockStubText)
		}
		if second[len(second)-1].EventType != "metadata" {
			t.Errorf("second request last event = %q, want metadata", second[len(second)-1].name())
		}
	})

	t.Run("STREAM_HOLD", func(t *testing.T) {
		s := newServer(time.Millisecond)
		t.Cleanup(func() { s.release("hold-id-1") })
		srv := httptest.NewServer(s.handler())
		t.Cleanup(srv.Close)

		body := `{"messages":[{"role":"user","content":[{"text":"STREAM_HOLD:hold-id-1"}]}]}`
		resp := postBedrock(t, srv, "/model/contract-model/converse-stream", body, nil)
		reader := bufio.NewReader(resp.Body)
		var frames []bedrockFrame
		for {
			frame, err := readBedrockFrame(reader)
			if err != nil {
				t.Fatalf("read before hold: %v", err)
			}
			frames = append(frames, frame)
			if frame.EventType == "contentBlockDelta" {
				break
			}
		}
		type result struct {
			frame bedrockFrame
			err   error
		}
		next := make(chan result, 1)
		go func() {
			frame, err := readBedrockFrame(reader)
			next <- result{frame, err}
		}()
		select {
		case got := <-next:
			t.Fatalf("held stream produced another frame %q before release (err=%v)", got.frame.name(), got.err)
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
		frames = append(frames, parseBedrockFrames(t, rest)...)
		if got := bedrockStreamedText(frames); got != bedrockStubText {
			t.Errorf("held stream text = %q, want %q", got, bedrockStubText)
		}
		if frames[len(frames)-1].EventType != "metadata" {
			t.Errorf("held stream last event = %q, want metadata", frames[len(frames)-1].name())
		}

		second := readAllBedrockFrames(t, postBedrock(t, srv, "/model/contract-model/converse-stream", body, nil))
		if second[len(second)-1].EventType != "metadata" {
			t.Errorf("second request last event = %q, want metadata", second[len(second)-1].name())
		}
	})
}

func TestBedrockStreamHoldReturnsOnContextCancel(t *testing.T) {
	s := newServer(time.Millisecond)
	handlerDone := make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.handler().ServeHTTP(w, r)
		if strings.HasPrefix(r.URL.Path, "/model/") {
			once.Do(func() { close(handlerDone) })
		}
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithCancel(t.Context())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/model/m/converse-stream",
		strings.NewReader(`{"messages":[{"role":"user","content":[{"text":"STREAM_HOLD:cancel-id-1"}]}]}`))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post stream: %v", err)
	}
	reader := bufio.NewReader(resp.Body)
	for {
		frame, err := readBedrockFrame(reader)
		if err != nil {
			t.Fatalf("read before cancel: %v", err)
		}
		if frame.EventType == "contentBlockDelta" {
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

func TestBedrockStreamPauseDelaysTheNextDelta(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	resp := postBedrock(t, srv, "/model/contract-model/converse-stream",
		`{"messages":[{"role":"user","content":[{"text":"STREAM_PAUSE_80"}]}]}`, nil)
	reader := bufio.NewReader(resp.Body)
	var firstDelta, secondDelta time.Time
	for {
		frame, err := readBedrockFrame(reader)
		if err != nil {
			t.Fatalf("read stream: %v", err)
		}
		if frame.EventType != "contentBlockDelta" {
			continue
		}
		if firstDelta.IsZero() {
			firstDelta = time.Now()
			continue
		}
		secondDelta = time.Now()
		break
	}
	if gap := secondDelta.Sub(firstDelta); gap < 60*time.Millisecond {
		t.Errorf("gap between deltas = %s, want the STREAM_PAUSE delay", gap)
	}
}

func TestBedrockStreamSilenceSendsOnlyPingsBeforeContent(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	start := time.Now()
	resp := postBedrock(t, srv, "/model/contract-model/converse-stream",
		`{"messages":[{"role":"user","content":[{"text":"STREAM_SILENCE_1"}]}]}`, nil)
	reader := bufio.NewReader(resp.Body)
	pings := 0
	for {
		frame, err := readBedrockFrame(reader)
		if err != nil {
			t.Fatalf("read stream: %v", err)
		}
		if frame.EventType == "ping" {
			pings++
			continue
		}
		if frame.EventType == "messageStart" {
			break
		}
		t.Fatalf("frame %q arrived before the silent stretch ended", frame.name())
	}
	if pings == 0 {
		t.Error("STREAM_SILENCE sent no keepalive pings")
	}
	if elapsed := time.Since(start); elapsed < 900*time.Millisecond {
		t.Errorf("content began after %s, want the STREAM_SILENCE stretch", elapsed)
	}
}

func TestBedrockTLSListenerServesAndRecordsTLS(t *testing.T) {
	certFile, keyFile, pool := writeTestCertificate(t)
	s := newServer(time.Millisecond)
	ln, err := newTLSListener("127.0.0.1:0", certFile, keyFile)
	if err != nil {
		t.Fatalf("newTLSListener: %v", err)
	}
	httpSrv := &http.Server{Handler: s.handler()}
	go func() { _ = httpSrv.Serve(ln) }()
	t.Cleanup(func() { _ = httpSrv.Close() })

	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}
	req, err := http.NewRequest(http.MethodPost, "https://"+ln.Addr().String()+"/model/contract-model/converse-stream",
		strings.NewReader(`{"messages":[{"role":"user","content":[{"text":"hello"}]}]}`))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer bedrock-api-key-tls")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("post over TLS: %v", err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); got != bedrockContentType {
		t.Fatalf("Content-Type = %q, want %s", got, bedrockContentType)
	}
	frames := readAllBedrockFrames(t, resp)
	if frames[len(frames)-1].EventType != "metadata" {
		t.Fatalf("last frame = %q, want metadata", frames[len(frames)-1].name())
	}

	callsResp, err := client.Get("https://" + ln.Addr().String() + "/calls")
	if err != nil {
		t.Fatalf("get calls over TLS: %v", err)
	}
	defer callsResp.Body.Close()
	var body struct {
		Calls []record `json:"calls"`
	}
	if err := json.NewDecoder(callsResp.Body).Decode(&body); err != nil {
		t.Fatalf("decode calls: %v", err)
	}
	if len(body.Calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(body.Calls))
	}
	if !body.Calls[0].TLS {
		t.Error("record tls = false, want true for a request over the TLS listener")
	}
	wantAuth := sha256Hex("Bearer bedrock-api-key-tls")
	if body.Calls[0].AuthorizationSHA256 != wantAuth {
		t.Errorf("authorization_sha256 = %q, want the bearer header's digest", body.Calls[0].AuthorizationSHA256)
	}
}

func writeTestCertificate(t *testing.T) (string, string, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "stub-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	dir := t.TempDir()
	certFile := dir + "/server.pem"
	keyFile := dir + "/server.key"
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatalf("write certificate: %v", err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse certificate: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return certFile, keyFile, pool
}
