package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type openaiTestChunk struct {
	Data map[string]any
	Done bool
}

func parseOpenAISSE(t *testing.T, raw []byte) []openaiTestChunk {
	t.Helper()
	var chunks []openaiTestChunk
	for _, block := range strings.Split(string(raw), "\n\n") {
		if strings.TrimSpace(block) == "" {
			continue
		}
		var data []string
		for _, line := range strings.Split(block, "\n") {
			if strings.HasPrefix(line, "data: ") {
				data = append(data, strings.TrimPrefix(line, "data: "))
			}
		}
		if len(data) == 0 {
			continue
		}
		payload := strings.Join(data, "\n")
		if payload == "[DONE]" {
			chunks = append(chunks, openaiTestChunk{Done: true})
			continue
		}
		var decoded map[string]any
		if err := json.Unmarshal([]byte(payload), &decoded); err != nil {
			t.Fatalf("chunk data is not JSON: %v (%q)", err, payload)
		}
		chunks = append(chunks, openaiTestChunk{Data: decoded})
	}
	return chunks
}

func readAllOpenAIChunks(t *testing.T, resp *http.Response) []openaiTestChunk {
	t.Helper()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return parseOpenAISSE(t, raw)
}

func readOpenAIChunk(r *bufio.Reader) (openaiTestChunk, error) {
	var data []string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return openaiTestChunk{}, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if len(data) == 0 {
				continue
			}
			payload := strings.Join(data, "\n")
			if payload == "[DONE]" {
				return openaiTestChunk{Done: true}, nil
			}
			var decoded map[string]any
			if err := json.Unmarshal([]byte(payload), &decoded); err != nil {
				return openaiTestChunk{}, fmt.Errorf("chunk data is not JSON: %w (%q)", err, payload)
			}
			return openaiTestChunk{Data: decoded}, nil
		}
		if strings.HasPrefix(line, "data: ") {
			data = append(data, strings.TrimPrefix(line, "data: "))
		}
	}
}

func openaiChoices(t *testing.T, chunk openaiTestChunk) []any {
	t.Helper()
	choices, ok := chunk.Data["choices"].([]any)
	if !ok {
		t.Fatalf("chunk choices = %v, want an array", chunk.Data["choices"])
	}
	return choices
}

func openaiChoice(t *testing.T, chunk openaiTestChunk) map[string]any {
	t.Helper()
	choices := openaiChoices(t, chunk)
	if len(choices) != 1 {
		t.Fatalf("choices = %d, want 1", len(choices))
	}
	choice, ok := choices[0].(map[string]any)
	if !ok {
		t.Fatalf("choice = %v, want an object", choices[0])
	}
	return choice
}

func openaiDelta(t *testing.T, chunk openaiTestChunk) map[string]any {
	t.Helper()
	delta, ok := openaiChoice(t, chunk)["delta"].(map[string]any)
	if !ok {
		t.Fatalf("delta = %v, want an object", openaiChoice(t, chunk)["delta"])
	}
	return delta
}

func openaiContentDelta(t *testing.T, chunk openaiTestChunk) (string, bool) {
	t.Helper()
	if chunk.Done {
		return "", false
	}
	choices, _ := chunk.Data["choices"].([]any)
	if len(choices) == 0 {
		return "", false
	}
	choice, _ := choices[0].(map[string]any)
	delta, _ := choice["delta"].(map[string]any)
	content, ok := delta["content"].(string)
	return content, ok
}

func openaiStreamedText(t *testing.T, chunks []openaiTestChunk) string {
	t.Helper()
	var b strings.Builder
	for _, chunk := range chunks {
		if content, ok := openaiContentDelta(t, chunk); ok {
			b.WriteString(content)
		}
	}
	return b.String()
}

func TestOpenAIStreamChunksMatchTheSequence(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	resp := postChat(t, srv, `{
		"model": "contract-model",
		"stream": true,
		"stream_options": {"include_usage": true},
		"messages": [{"role": "user", "content": "hello"}]
	}`, nil)

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("Content-Type = %q, want text/event-stream", got)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if !strings.HasSuffix(string(raw), "data: [DONE]\n\n") {
		t.Fatalf("body does not end with a data: [DONE] frame: %q", raw)
	}
	chunks := parseOpenAISSE(t, raw)
	if len(chunks) != 6 {
		t.Fatalf("chunks = %d, want role, two deltas, finish, usage and [DONE]", len(chunks))
	}
	if chunks[0].Data["object"] != "chat.completion.chunk" || chunks[0].Data["model"] != "contract-model" {
		t.Errorf("first chunk = %v, want chat.completion.chunk for contract-model", chunks[0].Data)
	}
	if id, _ := chunks[0].Data["id"].(string); !strings.HasPrefix(id, "chatcmpl-stub-") {
		t.Errorf("chunk id = %q, want a chatcmpl-stub id", id)
	}
	if created, ok := chunks[0].Data["created"].(float64); !ok || created <= 0 {
		t.Errorf("created = %v, want a positive unix timestamp", chunks[0].Data["created"])
	}
	if got := openaiDelta(t, chunks[0])["role"]; got != "assistant" {
		t.Errorf("role delta = %v, want assistant", got)
	}
	for i, want := range []string{"stub ", "answer"} {
		chunk := chunks[1+i]
		if got := openaiDelta(t, chunk)["content"]; got != want {
			t.Errorf("delta %d content = %v, want %q", i, got, want)
		}
		if reason := openaiChoice(t, chunk)["finish_reason"]; reason != nil {
			t.Errorf("delta %d finish_reason = %v, want null", i, reason)
		}
	}
	finish := openaiChoice(t, chunks[3])
	if finish["finish_reason"] != "stop" {
		t.Errorf("finish_reason = %v, want stop", finish["finish_reason"])
	}
	if delta := finish["delta"].(map[string]any); len(delta) != 0 {
		t.Errorf("finish delta = %v, want an empty object", delta)
	}
	if choices := openaiChoices(t, chunks[4]); len(choices) != 0 {
		t.Errorf("usage chunk choices = %v, want []", choices)
	}
	usageObj, ok := chunks[4].Data["usage"].(map[string]any)
	if !ok {
		t.Fatalf("usage chunk = %v, want a usage object", chunks[4].Data)
	}
	if usageObj["prompt_tokens"] != float64(openaiInputTokens) ||
		usageObj["completion_tokens"] != float64(openaiOutputTokens) ||
		usageObj["total_tokens"] != float64(openaiInputTokens+openaiOutputTokens) {
		t.Errorf("usage = %v, want prompt %d completion %d total %d",
			usageObj, openaiInputTokens, openaiOutputTokens, openaiInputTokens+openaiOutputTokens)
	}
	if !chunks[5].Done {
		t.Errorf("last chunk = %v, want [DONE]", chunks[5].Data)
	}
	if got := openaiStreamedText(t, chunks); got != openaiStubText {
		t.Errorf("streamed text = %q, want %q", got, openaiStubText)
	}
	for i := 1; i < 4; i++ {
		if chunks[i].Data["id"] != chunks[0].Data["id"] || chunks[i].Data["created"] != chunks[0].Data["created"] {
			t.Errorf("chunk %d id/created = %v/%v, want the same as the first chunk",
				i, chunks[i].Data["id"], chunks[i].Data["created"])
		}
		if _, ok := chunks[i].Data["usage"]; ok {
			t.Errorf("chunk %d carries usage, want it only on the usage chunk", i)
		}
	}

	calls := callsFrom(t, srv)
	if len(calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(calls))
	}
	rec := calls[0]
	if rec.Route != "/v1/chat/completions" || !rec.Stream || rec.Reply != "text" ||
		rec.Model != "contract-model" || rec.LastUserText != "hello" || rec.FinalRole != "user" {
		t.Errorf("record = %+v, want a streamed text request on /v1/chat/completions", rec)
	}
}

func TestOpenAIStreamUsageChunkRequiresIncludeUsage(t *testing.T) {
	cases := []struct {
		name      string
		body      string
		wantUsage bool
	}{
		{
			name:      "include_usage true",
			body:      `{"model":"m","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hello"}]}`,
			wantUsage: true,
		},
		{
			name: "stream_options absent",
			body: `{"model":"m","stream":true,"messages":[{"role":"user","content":"hello"}]}`,
		},
		{
			name: "include_usage false",
			body: `{"model":"m","stream":true,"stream_options":{"include_usage":false},"messages":[{"role":"user","content":"hello"}]}`,
		},
		{
			name: "stream_options empty",
			body: `{"model":"m","stream":true,"stream_options":{},"messages":[{"role":"user","content":"hello"}]}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := stubServer(t, time.Millisecond)
			chunks := readAllOpenAIChunks(t, postChat(t, srv, tc.body, nil))
			if len(chunks) == 0 || !chunks[len(chunks)-1].Done {
				t.Fatalf("chunks = %v, want a stream ending with [DONE]", chunks)
			}
			usageChunks := 0
			finishIndex := -1
			for i, chunk := range chunks {
				if chunk.Done {
					continue
				}
				if _, ok := chunk.Data["usage"]; ok {
					usageChunks++
					if finishIndex < 0 {
						t.Errorf("usage chunk at %d arrived before the finish chunk", i)
					}
				}
				choices, _ := chunk.Data["choices"].([]any)
				if len(choices) == 1 {
					if reason, ok := choices[0].(map[string]any)["finish_reason"].(string); ok && reason != "" {
						finishIndex = i
					}
				}
			}
			if finishIndex < 0 {
				t.Fatal("stream carried no finish_reason chunk")
			}
			if tc.wantUsage && usageChunks != 1 {
				t.Errorf("usage chunks = %d, want 1 when include_usage is true", usageChunks)
			}
			if !tc.wantUsage && usageChunks != 0 {
				t.Errorf("usage chunks = %d, want none without include_usage", usageChunks)
			}
		})
	}
}

func TestOpenAIJSONTwinMatchesTheStream(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	streamChunks := readAllOpenAIChunks(t, postChat(t, srv, `{
		"model": "contract-model",
		"stream": true,
		"stream_options": {"include_usage": true},
		"messages": [{"role": "user", "content": "hello"}]
	}`, nil))

	var streamFinish string
	var streamUsage map[string]any
	for _, chunk := range streamChunks {
		if chunk.Done {
			continue
		}
		choices, _ := chunk.Data["choices"].([]any)
		if len(choices) == 1 {
			if reason, ok := choices[0].(map[string]any)["finish_reason"].(string); ok && reason != "" {
				streamFinish = reason
			}
		}
		if u, ok := chunk.Data["usage"].(map[string]any); ok {
			streamUsage = u
		}
	}
	if streamFinish != "stop" || streamUsage == nil {
		t.Fatalf("stream finish/usage = %q/%v, want stop with usage", streamFinish, streamUsage)
	}

	jsonResp := postChat(t, srv, `{
		"model": "contract-model",
		"messages": [{"role": "user", "content": "hello"}]
	}`, nil)
	if got := jsonResp.Header.Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", got)
	}
	completion := decodeCompletion(t, jsonResp)
	if completion.Choices[0].FinishReason != streamFinish {
		t.Errorf("JSON finish_reason = %q, stream = %q", completion.Choices[0].FinishReason, streamFinish)
	}
	if completion.Choices[0].Message.Content == nil || *completion.Choices[0].Message.Content != openaiStreamedText(t, streamChunks) {
		t.Errorf("JSON content = %v, stream = %q", completion.Choices[0].Message.Content, openaiStreamedText(t, streamChunks))
	}
	if completion.Usage.PromptTokens != int(streamUsage["prompt_tokens"].(float64)) ||
		completion.Usage.CompletionTokens != int(streamUsage["completion_tokens"].(float64)) ||
		completion.Usage.TotalTokens != int(streamUsage["total_tokens"].(float64)) {
		t.Errorf("JSON usage = %+v, stream = %v", completion.Usage, streamUsage)
	}

	calls := callsFrom(t, srv)
	if len(calls) != 2 {
		t.Fatalf("calls = %d, want 2", len(calls))
	}
	if !calls[0].Stream || calls[0].Route != "/v1/chat/completions" {
		t.Errorf("stream record = %+v, want stream true on /v1/chat/completions", calls[0])
	}
	if calls[1].Stream || calls[1].Route != "/v1/chat/completions" {
		t.Errorf("sync record = %+v, want stream false on /v1/chat/completions", calls[1])
	}
}

func TestOpenAIStreamToolCallSendsArgumentFragments(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	resp := postChat(t, srv, `{
		"model": "contract-model",
		"stream": true,
		"stream_options": {"include_usage": true},
		"messages": [{"role": "user", "content": "STREAM_TOOL weather"}],
		"tools": [{
			"type": "function",
			"function": {
				"name": "get_weather",
				"parameters": {
					"type": "object",
					"properties": {"city": {"type": "string"}, "days": {"type": "integer", "minimum": 2}}
				}
			}
		}]
	}`, nil)
	chunks := readAllOpenAIChunks(t, resp)

	if len(chunks) < 5 {
		t.Fatalf("chunks = %d, want a tool stream", len(chunks))
	}
	if got := openaiDelta(t, chunks[0])["role"]; got != "assistant" {
		t.Fatalf("first chunk role = %v, want assistant", got)
	}
	var (
		id, name string
		args     strings.Builder
		deltas   int
		finish   string
	)
	for _, chunk := range chunks {
		if chunk.Done {
			continue
		}
		choices, _ := chunk.Data["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		choice := choices[0].(map[string]any)
		if reason, ok := choice["finish_reason"].(string); ok && reason != "" {
			finish = reason
		}
		delta := choice["delta"].(map[string]any)
		tcs, ok := delta["tool_calls"].([]any)
		if !ok {
			continue
		}
		for _, raw := range tcs {
			tc := raw.(map[string]any)
			if tc["index"] != float64(0) {
				t.Errorf("tool call index = %v, want 0", tc["index"])
			}
			if v, ok := tc["id"].(string); ok && v != "" {
				if deltas != 0 {
					t.Errorf("tool call id %q repeated on delta %d", v, deltas)
				}
				id = v
			}
			if v, ok := tc["type"].(string); ok && v != "" && v != "function" {
				t.Errorf("tool call type = %q, want function", v)
			}
			fn, ok := tc["function"].(map[string]any)
			if !ok {
				t.Fatalf("tool call function = %v, want an object", tc["function"])
			}
			if v, ok := fn["name"].(string); ok && v != "" {
				if deltas != 0 {
					t.Errorf("tool call name %q repeated on delta %d", v, deltas)
				}
				name = v
			}
			fragment, ok := fn["arguments"].(string)
			if !ok {
				t.Fatalf("tool call arguments = %v, want a string", fn["arguments"])
			}
			args.WriteString(fragment)
			deltas++
		}
	}
	if deltas < 2 {
		t.Errorf("tool call deltas = %d, want argument fragments", deltas)
	}
	if id == "" || name != "get_weather" {
		t.Errorf("tool call id/name = %q/%q, want an id and get_weather", id, name)
	}
	var input map[string]any
	if err := json.Unmarshal([]byte(args.String()), &input); err != nil {
		t.Fatalf("assembled arguments %q are not JSON: %v", args.String(), err)
	}
	if input["city"] != "stub" || input["days"] != float64(2) {
		t.Errorf("assembled arguments = %v, want the schema's minimum instance", input)
	}
	if finish != "tool_calls" {
		t.Errorf("finish_reason = %q, want tool_calls", finish)
	}
	if !chunks[len(chunks)-1].Done {
		t.Error("tool stream did not end with [DONE]")
	}

	jsonResp := postChat(t, srv, `{
		"model": "contract-model",
		"messages": [{"role": "user", "content": "STREAM_TOOL weather"}],
		"tools": [{
			"type": "function",
			"function": {
				"name": "get_weather",
				"parameters": {
					"type": "object",
					"properties": {"city": {"type": "string"}, "days": {"type": "integer", "minimum": 2}}
				}
			}
		}]
	}`, nil)
	completion := decodeCompletion(t, jsonResp)
	choice := completion.Choices[0]
	if choice.FinishReason != "tool_calls" || choice.Message.Content != nil || len(choice.Message.ToolCalls) != 1 {
		t.Fatalf("JSON twin choice = %+v, want one tool call and null content", choice)
	}
	twin := choice.Message.ToolCalls[0]
	if twin.ID == "" || twin.Function.Name != "get_weather" {
		t.Errorf("JSON tool call = %+v, want an id and get_weather", twin)
	}
	var twinArgs map[string]any
	if err := json.Unmarshal([]byte(twin.Function.Arguments), &twinArgs); err != nil {
		t.Fatalf("JSON arguments are not JSON: %v", err)
	}
	if twinArgs["city"] != "stub" || twinArgs["days"] != float64(2) {
		t.Errorf("JSON arguments = %v, want the schema's minimum instance", twinArgs)
	}

	calls := callsFrom(t, srv)
	if len(calls) != 2 {
		t.Fatalf("calls = %d, want 2", len(calls))
	}
	if !calls[0].Stream || calls[0].Reply != "tool_call" ||
		len(calls[0].IssuedToolCallIDs) != 1 || calls[0].IssuedToolCallIDs[0] != id {
		t.Errorf("stream record = %+v, want tool_call issuing %s", calls[0], id)
	}
	if calls[1].Stream || calls[1].Reply != "tool_call" ||
		len(calls[1].IssuedToolCallIDs) != 1 || calls[1].IssuedToolCallIDs[0] != twin.ID {
		t.Errorf("JSON record = %+v, want tool_call issuing %s", calls[1], twin.ID)
	}
}

func TestOpenAIStreamJSONSchemaRecordsTheFormatType(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	chunks := readAllOpenAIChunks(t, postChat(t, srv, `{
		"model": "contract-model",
		"stream": true,
		"messages": [{"role": "user", "content": "structured please"}],
		"response_format": {
			"type": "json_schema",
			"json_schema": {
				"name": "answer",
				"strict": true,
				"schema": {
					"type": "object",
					"properties": {"summary": {"type": "string"}},
					"required": ["summary"]
				}
			}
		}
	}`, nil))

	var answer map[string]any
	if err := json.Unmarshal([]byte(openaiStreamedText(t, chunks)), &answer); err != nil {
		t.Fatalf("streamed content is not JSON: %v", err)
	}
	if answer["summary"] != "stub" {
		t.Errorf("answer = %v, want the schema's instance", answer)
	}
	calls := callsFrom(t, srv)
	if len(calls) != 1 || calls[0].ResponseFormatType != "json_schema" {
		t.Errorf("calls = %+v, want response_format_type json_schema", calls)
	}
}

func TestOpenAIStreamSlowRecordsTheDelay(t *testing.T) {
	srv := stubServer(t, 60*time.Millisecond)
	chunks := readAllOpenAIChunks(t, postChat(t, srv, `{
		"model": "contract-model",
		"stream": true,
		"messages": [{"role": "user", "content": "SLOW: take your time"}]
	}`, nil))
	if len(chunks) == 0 || !chunks[len(chunks)-1].Done {
		t.Fatalf("stream = %v, want a stream ending with [DONE]", chunks)
	}
	calls := callsFrom(t, srv)
	if len(calls) != 1 || calls[0].DelayMS != 60 {
		t.Errorf("calls = %+v, want delay_ms 60", calls)
	}
}

func TestOpenAIStreamFaultMarkersFireOncePerID(t *testing.T) {
	t.Run("STREAM_ERROR", func(t *testing.T) {
		srv := stubServer(t, time.Millisecond)
		body := `{"model":"m","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"STREAM_ERROR:err-id-1"}]}`
		resp := postChat(t, srv, body, nil)
		if resp.Header.Get("X-Should-Retry") != "" || resp.Header.Get("Retry-After") != "" {
			t.Fatalf("fault response carries retry headers: %v", resp.Header)
		}
		chunks := readAllOpenAIChunks(t, resp)
		if len(chunks) < 3 {
			t.Fatalf("chunks = %d, want role, a content delta and an error chunk", len(chunks))
		}
		last := chunks[len(chunks)-1]
		if last.Done {
			t.Fatal("stream ended with [DONE] instead of an error chunk")
		}
		errObj, ok := last.Data["error"].(map[string]any)
		if !ok {
			t.Fatalf("last chunk = %v, want an OpenAI error chunk", last.Data)
		}
		if errObj["type"] != "server_error" || errObj["message"] == "" {
			t.Errorf("error chunk = %v, want type server_error with a message", errObj)
		}
		sawDelta := false
		for _, chunk := range chunks[:len(chunks)-1] {
			if chunk.Done {
				t.Fatal("stream carried [DONE] before the error chunk")
			}
			choices, _ := chunk.Data["choices"].([]any)
			if len(choices) == 1 {
				if reason, ok := choices[0].(map[string]any)["finish_reason"].(string); ok && reason != "" {
					t.Errorf("finish_reason %q arrived before the error chunk", reason)
				}
			}
			if _, ok := openaiContentDelta(t, chunk); ok {
				sawDelta = true
			}
		}
		if !sawDelta {
			t.Fatal("error chunk arrived before any content delta")
		}

		second := readAllOpenAIChunks(t, postChat(t, srv, body, nil))
		if got := openaiStreamedText(t, second); got != openaiStubText {
			t.Errorf("second request text = %q, want %q", got, openaiStubText)
		}
		if len(second) == 0 || !second[len(second)-1].Done {
			t.Errorf("second request = %v, want a stream ending with [DONE]", second)
		}
	})

	t.Run("STREAM_ERROR tool", func(t *testing.T) {
		srv := stubServer(t, time.Millisecond)
		body := `{
			"model": "m",
			"stream": true,
			"messages": [{"role": "user", "content": "STREAM_TOOL STREAM_ERROR:err-tool-1"}],
			"tools": [{"type": "function", "function": {"name": "get_weather", "parameters": {"type": "object"}}}]
		}`
		chunks := readAllOpenAIChunks(t, postChat(t, srv, body, nil))
		if len(chunks) < 3 {
			t.Fatalf("chunks = %d, want role, a tool delta and an error chunk", len(chunks))
		}
		last := chunks[len(chunks)-1]
		if _, ok := last.Data["error"].(map[string]any); !ok {
			t.Fatalf("last chunk = %v, want an error chunk", last.Data)
		}
		sawToolDelta := false
		for _, chunk := range chunks[:len(chunks)-1] {
			if chunk.Done {
				t.Fatal("stream carried [DONE] before the error chunk")
			}
			choices, _ := chunk.Data["choices"].([]any)
			if len(choices) != 1 {
				continue
			}
			delta, _ := choices[0].(map[string]any)["delta"].(map[string]any)
			if _, ok := delta["tool_calls"].([]any); ok {
				sawToolDelta = true
			}
		}
		if !sawToolDelta {
			t.Fatal("error chunk arrived before any tool_calls delta")
		}
	})

	t.Run("STREAM_CUT", func(t *testing.T) {
		srv := stubServer(t, time.Millisecond)
		body := `{"model":"m","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"STREAM_CUT:cut-id-1"}]}`
		chunks := readAllOpenAIChunks(t, postChat(t, srv, body, nil))
		if len(chunks) != 2 {
			t.Fatalf("cut chunks = %v, want role and the first content delta", chunks)
		}
		if got := openaiDelta(t, chunks[0])["role"]; got != "assistant" {
			t.Fatalf("first chunk role = %v, want assistant", got)
		}
		if content, ok := openaiContentDelta(t, chunks[1]); !ok || content != "stub " {
			t.Fatalf("second chunk content = %q (ok=%v), want the first delta", content, ok)
		}
		for _, chunk := range chunks {
			if chunk.Done {
				t.Fatal("cut stream carried [DONE]")
			}
			if _, ok := chunk.Data["usage"]; ok {
				t.Fatal("cut stream carried a usage chunk")
			}
		}
		second := readAllOpenAIChunks(t, postChat(t, srv, body, nil))
		if got := openaiStreamedText(t, second); got != openaiStubText {
			t.Errorf("second request text = %q, want %q", got, openaiStubText)
		}
		if len(second) == 0 || !second[len(second)-1].Done {
			t.Errorf("second request = %v, want a stream ending with [DONE]", second)
		}
	})

	t.Run("STREAM_HOLD", func(t *testing.T) {
		s := newServer(time.Millisecond)
		t.Cleanup(func() { s.release("hold-id-1") })
		srv := httptest.NewServer(s.handler())
		t.Cleanup(srv.Close)

		body := `{"model":"m","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"STREAM_HOLD:hold-id-1"}]}`
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(body))
		if err != nil {
			t.Fatalf("build request: %v", err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("post chat: %v", err)
		}
		defer resp.Body.Close()
		reader := bufio.NewReader(resp.Body)
		var chunks []openaiTestChunk
		for {
			chunk, err := readOpenAIChunk(reader)
			if err != nil {
				t.Fatalf("read before hold: %v", err)
			}
			chunks = append(chunks, chunk)
			if _, ok := openaiContentDelta(t, chunk); ok {
				break
			}
		}
		type result struct {
			chunk openaiTestChunk
			err   error
		}
		next := make(chan result, 1)
		go func() {
			chunk, err := readOpenAIChunk(reader)
			next <- result{chunk: chunk, err: err}
		}()
		select {
		case got := <-next:
			t.Fatalf("held stream produced another chunk before release (err=%v)", got.err)
		case <-time.After(100 * time.Millisecond):
		}
		postRelease(t, srv, "hold-id-1")
		select {
		case got := <-next:
			if got.err != nil {
				t.Fatalf("read after release: %v", got.err)
			}
			chunks = append(chunks, got.chunk)
		case <-time.After(5 * time.Second):
			t.Fatal("held stream did not resume after release")
		}
		rest, err := io.ReadAll(reader)
		if err != nil {
			t.Fatalf("read rest: %v", err)
		}
		chunks = append(chunks, parseOpenAISSE(t, rest)...)
		if got := openaiStreamedText(t, chunks); got != openaiStubText {
			t.Errorf("held stream text = %q, want %q", got, openaiStubText)
		}
		if len(chunks) == 0 || !chunks[len(chunks)-1].Done {
			t.Errorf("held stream = %v, want a stream ending with [DONE]", chunks)
		}

		second := readAllOpenAIChunks(t, postChat(t, srv, body, nil))
		if len(second) == 0 || !second[len(second)-1].Done {
			t.Errorf("second request = %v, want a stream ending with [DONE]", second)
		}
	})
}

func TestOpenAIStreamHoldReturnsOnContextCancel(t *testing.T) {
	s := newServer(time.Millisecond)
	handlerDone := make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.handler().ServeHTTP(w, r)
		if r.URL.Path == "/v1/chat/completions" {
			once.Do(func() { close(handlerDone) })
		}
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithCancel(t.Context())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"STREAM_HOLD:cancel-id-1"}]}`))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post chat: %v", err)
	}
	reader := bufio.NewReader(resp.Body)
	for {
		chunk, err := readOpenAIChunk(reader)
		if err != nil {
			t.Fatalf("read before cancel: %v", err)
		}
		if _, ok := openaiContentDelta(t, chunk); ok {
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

func TestOpenAIStreamPauseDelaysTheNextDelta(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	resp := postChat(t, srv, `{"model":"m","stream":true,"messages":[{"role":"user","content":"STREAM_PAUSE_80"}]}`, nil)
	reader := bufio.NewReader(resp.Body)
	var firstDelta, secondDelta time.Time
	for {
		chunk, err := readOpenAIChunk(reader)
		if err != nil {
			t.Fatalf("read stream: %v", err)
		}
		if chunk.Done {
			t.Fatal("stream ended before two content deltas")
		}
		if _, ok := openaiContentDelta(t, chunk); !ok {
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

func TestOpenAIStreamSilenceSendsOnlyKeepalivesBeforeContent(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	start := time.Now()
	resp := postChat(t, srv, `{"model":"m","stream":true,"messages":[{"role":"user","content":"STREAM_SILENCE_1"}]}`, nil)
	reader := bufio.NewReader(resp.Body)
	pings := 0
	var firstChunk openaiTestChunk
	var firstAt time.Time
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read stream: %v", err)
		}
		line = strings.TrimRight(line, "\r\n")
		if strings.HasPrefix(line, ":") {
			pings++
			continue
		}
		if strings.HasPrefix(line, "data: ") {
			firstAt = time.Now()
			payload := strings.TrimPrefix(line, "data: ")
			var decoded map[string]any
			if err := json.Unmarshal([]byte(payload), &decoded); err != nil {
				t.Fatalf("first chunk data is not JSON: %v (%q)", err, payload)
			}
			firstChunk = openaiTestChunk{Data: decoded}
			if _, err := reader.ReadString('\n'); err != nil {
				t.Fatalf("read frame terminator: %v", err)
			}
			break
		}
		if line != "" {
			t.Fatalf("unexpected line before content: %q", line)
		}
	}
	if pings == 0 {
		t.Error("STREAM_SILENCE sent no keepalive comments")
	}
	if elapsed := firstAt.Sub(start); elapsed < 900*time.Millisecond {
		t.Errorf("content began after %s, want the STREAM_SILENCE stretch", elapsed)
	}
	if got := openaiDelta(t, firstChunk)["role"]; got != "assistant" {
		t.Errorf("first chunk role = %v, want assistant", got)
	}
	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read rest: %v", err)
	}
	chunks := append([]openaiTestChunk{firstChunk}, parseOpenAISSE(t, rest)...)
	if len(chunks) == 0 || !chunks[len(chunks)-1].Done {
		t.Errorf("silent stream = %v, want a stream ending with [DONE]", chunks)
	}
	if got := openaiStreamedText(t, chunks); got != openaiStubText {
		t.Errorf("silent stream text = %q, want %q", got, openaiStubText)
	}
}
