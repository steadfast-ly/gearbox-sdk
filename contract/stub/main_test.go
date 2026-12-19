package main

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

func postChat(t *testing.T, srv *httptest.Server, body string, headers map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post chat: %v", err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func decodeCompletion(t *testing.T, resp *http.Response) chatCompletion {
	t.Helper()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var completion chatCompletion
	if err := json.NewDecoder(resp.Body).Decode(&completion); err != nil {
		t.Fatalf("decode completion: %v", err)
	}
	return completion
}

func stubServer(t *testing.T, delay time.Duration) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(newServer(delay).handler())
	t.Cleanup(srv.Close)
	return srv
}

func TestTLSListenerRecordsTLSForChatAndMessages(t *testing.T) {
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
	requests := []struct {
		route string
		body  string
	}{
		{"/v1/chat/completions", `{"model":"contract-model","messages":[{"role":"user","content":"hello"}]}`},
		{"/v1/messages", `{"model":"contract-model","messages":[{"role":"user","content":[{"type":"text","text":"hello"}]}]}`},
	}
	for _, tc := range requests {
		resp, err := client.Post("https://"+ln.Addr().String()+tc.route, "application/json", strings.NewReader(tc.body))
		if err != nil {
			t.Fatalf("post %s over TLS: %v", tc.route, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("post %s status = %d, want 200", tc.route, resp.StatusCode)
		}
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
	if len(body.Calls) != len(requests) {
		t.Fatalf("calls = %d, want %d", len(body.Calls), len(requests))
	}
	for i, tc := range requests {
		if body.Calls[i].Route != tc.route {
			t.Errorf("call %d route = %q, want %q", i, body.Calls[i].Route, tc.route)
		}
		if !body.Calls[i].TLS {
			t.Errorf("call %d (%s) tls = false, want true for a request over the TLS listener", i, tc.route)
		}
	}
}

func TestTextIsTheDefaultAnswer(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	completion := decodeCompletion(t, postChat(t, srv, `{
		"model": "contract-model",
		"messages": [{"role": "user", "content": "hello"}]
	}`, nil))

	if len(completion.Choices) != 1 {
		t.Fatalf("choices = %d, want 1", len(completion.Choices))
	}
	choice := completion.Choices[0]
	if choice.FinishReason != "stop" {
		t.Errorf("finish_reason = %q, want stop", choice.FinishReason)
	}
	if choice.Message.Content == nil || *choice.Message.Content != "stub answer" {
		t.Errorf("content = %v, want the stub's text answer", choice.Message.Content)
	}
	if completion.Usage.TotalTokens != 15 {
		t.Errorf("usage.total_tokens = %d, want 15", completion.Usage.TotalTokens)
	}
}

func TestToolTurnCallsTheFirstDeclaredTool(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	completion := decodeCompletion(t, postChat(t, srv, `{
		"model": "contract-model",
		"messages": [{"role": "user", "content": "TOOL: weather in Paris"}],
		"tools": [{
			"type": "function",
			"function": {
				"name": "get_weather",
				"parameters": {
					"type": "object",
					"properties": {"city": {"type": "string"}, "days": {"type": "integer", "minimum": 2}},
					"required": ["city", "days"]
				}
			}
		}]
	}`, nil))

	choice := completion.Choices[0]
	if choice.FinishReason != "tool_calls" {
		t.Fatalf("finish_reason = %q, want tool_calls", choice.FinishReason)
	}
	if choice.Message.Content != nil {
		t.Errorf("content = %v, want null on a tool turn", *choice.Message.Content)
	}
	if len(choice.Message.ToolCalls) != 1 {
		t.Fatalf("tool_calls = %d, want 1", len(choice.Message.ToolCalls))
	}
	call := choice.Message.ToolCalls[0]
	if call.Function.Name != "get_weather" {
		t.Errorf("tool name = %q, want get_weather", call.Function.Name)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(call.Function.Arguments), &args); err != nil {
		t.Fatalf("arguments are not JSON: %v", err)
	}
	if args["city"] != "stub" || args["days"] != float64(2) {
		t.Errorf("arguments = %v, want the schema's minimum instance", args)
	}
}

func TestAToolResultIsAnsweredAsText(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	completion := decodeCompletion(t, postChat(t, srv, `{
		"model": "contract-model",
		"messages": [
			{"role": "user", "content": "TOOL: weather in Paris"},
			{"role": "assistant", "content": null, "tool_calls": [{"id": "call_1", "type": "function", "function": {"name": "get_weather", "arguments": "{}"}}]},
			{"role": "tool", "tool_call_id": "call_1", "content": "sunny"}
		],
		"tools": [{"type": "function", "function": {"name": "get_weather", "parameters": {"type": "object", "properties": {"city": {"type": "string"}}}}}]
	}`, nil))

	choice := completion.Choices[0]
	if choice.FinishReason != "stop" || choice.Message.Content == nil || *choice.Message.Content != "stub answer" {
		t.Fatalf("a turn after a tool result must be text, got %+v", choice)
	}
}

func TestJSONSchemaTurnReturnsAConformingInstance(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	completion := decodeCompletion(t, postChat(t, srv, `{
		"model": "contract-model",
		"messages": [{"role": "user", "content": "structured please"}],
		"response_format": {
			"type": "json_schema",
			"json_schema": {
				"name": "answer",
				"strict": true,
				"schema": {
					"type": "object",
					"properties": {
						"summary": {"type": "string"},
						"score": {"type": "integer", "minimum": 7},
						"tags": {"type": "array", "items": {"type": "string"}},
						"detail": {"$ref": "#/$defs/detail"},
						"kind": {"enum": ["alpha", "beta"]}
					},
					"required": ["summary", "score", "tags", "detail", "kind"],
					"$defs": {"detail": {"type": "object", "properties": {"note": {"type": "string"}}}}
				}
			}
		}
	}`, nil))

	choice := completion.Choices[0]
	if choice.FinishReason != "stop" || choice.Message.Content == nil {
		t.Fatalf("structured turn = %+v, want text content", choice)
	}
	var answer map[string]any
	if err := json.Unmarshal([]byte(*choice.Message.Content), &answer); err != nil {
		t.Fatalf("content is not JSON: %v (%q)", err, *choice.Message.Content)
	}
	if answer["summary"] != "stub" || answer["score"] != float64(7) {
		t.Errorf("answer = %v, want the schema's instance", answer)
	}
	if answer["kind"] != "alpha" {
		t.Errorf("kind = %v, want the enum's first value", answer["kind"])
	}
	tags, ok := answer["tags"].([]any)
	if !ok || len(tags) != 1 || tags[0] != "stub" {
		t.Errorf("tags = %v, want one string item", answer["tags"])
	}
	detail, ok := answer["detail"].(map[string]any)
	if !ok || detail["note"] != "stub" {
		t.Errorf("detail = %v, want the $ref instance", answer["detail"])
	}
}

func TestSlowDelaysTheAnswer(t *testing.T) {
	srv := stubServer(t, 60*time.Millisecond)
	start := time.Now()
	completion := decodeCompletion(t, postChat(t, srv, `{
		"model": "contract-model",
		"messages": [{"role": "user", "content": "SLOW: take your time"}]
	}`, nil))
	elapsed := time.Since(start)

	if elapsed < 50*time.Millisecond {
		t.Errorf("answer took %s, want the SLOW delay", elapsed)
	}
	if completion.Choices[0].Message.Content == nil {
		t.Fatal("a SLOW turn still answers text")
	}
}

func TestCallsReportsTheAuthorizationDigest(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	postChat(t, srv, `{
		"model": "contract-model",
		"messages": [{"role": "user", "content": "hello"}],
		"tools": [{"type": "function", "function": {"name": "lookup", "parameters": {"type": "object"}}}]
	}`, map[string]string{"Authorization": "Bearer secret-key"})

	resp, err := http.Get(srv.URL + "/calls")
	if err != nil {
		t.Fatalf("get calls: %v", err)
	}
	defer resp.Body.Close()
	var body struct {
		Calls []record `json:"calls"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode calls: %v", err)
	}
	if len(body.Calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(body.Calls))
	}
	got := body.Calls[0]
	if got.AuthorizationSHA256 != sha256Hex("Bearer secret-key") {
		t.Errorf("authorization_sha256 = %q, want the header's digest", got.AuthorizationSHA256)
	}
	if got.AuthorizationSHA256 == "Bearer secret-key" {
		t.Fatal("the stub recorded the header instead of its digest")
	}
	if got.LastUserText != "hello" || got.Model != "contract-model" {
		t.Errorf("record = %+v, want the request's model and last message", got)
	}
	if len(got.ToolNames) != 1 || got.ToolNames[0] != "lookup" {
		t.Errorf("tool_names = %v, want [lookup]", got.ToolNames)
	}
}

func TestCallsRecordsTheLastUserTextAcrossAToolRoundTrip(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	postChat(t, srv, `{
		"model": "contract-model",
		"messages": [
			{"role": "user", "content": "TOOL tagged-prompt"},
			{"role": "assistant", "content": null, "tool_calls": [{"id": "call_1", "type": "function", "function": {"name": "get_weather", "arguments": "{}"}}]},
			{"role": "tool", "tool_call_id": "call_1", "content": "sunny"}
		],
		"tools": [{"type": "function", "function": {"name": "get_weather", "parameters": {"type": "object"}}}]
	}`, nil)

	resp, err := http.Get(srv.URL + "/calls")
	if err != nil {
		t.Fatalf("get calls: %v", err)
	}
	defer resp.Body.Close()
	var body struct {
		Calls []record `json:"calls"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode calls: %v", err)
	}
	if len(body.Calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(body.Calls))
	}
	if body.Calls[0].LastUserText != "TOOL tagged-prompt" {
		t.Errorf("last_user_text = %q, want the user prompt", body.Calls[0].LastUserText)
	}
	if body.Calls[0].FinalRole != "tool" {
		t.Errorf("final_role = %q, want tool", body.Calls[0].FinalRole)
	}
}

func TestCallsIsAnEmptyListBeforeAnyDispatch(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	resp, err := http.Get(srv.URL + "/calls")
	if err != nil {
		t.Fatalf("get calls: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read calls: %v", err)
	}
	if !strings.Contains(string(body), `"calls":[]`) {
		t.Errorf("body = %s, want an empty list, never null", body)
	}
	var decoded struct {
		Calls []record `json:"calls"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("decode calls: %v", err)
	}
	if decoded.Calls == nil {
		t.Error("calls decoded to null")
	}
}

func TestParseSlowDelayEnforcesTheSuiteFloor(t *testing.T) {
	cases := []struct {
		raw    string
		want   time.Duration
		substr string
	}{
		{"", defaultSlowDelay, ""},
		{"1000", time.Second, ""},
		{"2500", 2500 * time.Millisecond, ""},
		{"999", 0, "floor"},
		{"0", 0, "floor"},
		{"-1", 0, "floor"},
		{"soon", 0, "not an integer"},
	}
	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			got, err := parseSlowDelay(tc.raw)
			if tc.substr != "" {
				if err == nil {
					t.Fatalf("parseSlowDelay(%q) = %s, want an error", tc.raw, got)
				}
				if !strings.Contains(err.Error(), tc.substr) {
					t.Errorf("error %q does not contain %q", err, tc.substr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseSlowDelay(%q): %v", tc.raw, err)
			}
			if got != tc.want {
				t.Errorf("parseSlowDelay(%q) = %s, want %s", tc.raw, got, tc.want)
			}
		})
	}
}

func TestHealthzReportsThePid(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatalf("get healthz: %v", err)
	}
	defer resp.Body.Close()
	var body struct {
		PID int `json:"pid"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode healthz: %v", err)
	}
	if body.PID != os.Getpid() {
		t.Errorf("pid = %d, want the stub's %d", body.PID, os.Getpid())
	}
}

func holdRequest(t *testing.T, srv *httptest.Server, text string) <-chan *http.Response {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"`+text+`"}]}`))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	done := make(chan *http.Response, 1)
	go func() {
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			done <- nil
			return
		}
		done <- response
	}()
	return done
}

func assertHeld(t *testing.T, done <-chan *http.Response) {
	t.Helper()
	select {
	case response := <-done:
		if response != nil {
			response.Body.Close()
		}
		t.Fatal("a HOLD turn answered before its marker was released")
	case <-time.After(100 * time.Millisecond):
	}
}

func assertAnswered(t *testing.T, done <-chan *http.Response) {
	t.Helper()
	select {
	case response := <-done:
		if response == nil {
			t.Fatal("the HOLD request failed")
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Errorf("status = %d, want 200", response.StatusCode)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a released HOLD turn did not answer")
	}
}

func postRelease(t *testing.T, srv *httptest.Server, marker string) {
	t.Helper()
	response, err := http.Post(srv.URL+"/release?marker="+url.QueryEscape(marker), "application/json", nil)
	if err != nil {
		t.Fatalf("release %s: %v", marker, err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Errorf("release %s status = %d, want 204", marker, response.StatusCode)
	}
}

func TestHoldIsReleasedOnlyByItsMarkerAndStaysReleased(t *testing.T) {
	s := newServer(time.Millisecond)
	t.Cleanup(func() {
		s.release("marker-a")
		s.release("marker-b")
		s.release("marker-c")
	})
	srv := httptest.NewServer(s.handler())
	t.Cleanup(srv.Close)

	first := holdRequest(t, srv, "HOLD marker-a call 0")
	assertHeld(t, first)
	postRelease(t, srv, "marker-b")
	assertHeld(t, first)
	postRelease(t, srv, "marker-a")
	assertAnswered(t, first)

	assertAnswered(t, holdRequest(t, srv, "HOLD marker-a again"))

	second := holdRequest(t, srv, "HOLD marker-c call 0")
	assertHeld(t, second)
	postRelease(t, srv, "marker-c")
	assertAnswered(t, second)
}

func TestReleaseRequiresAMarker(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	response, err := http.Post(srv.URL+"/release", "application/json", nil)
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want 400 without a marker", response.StatusCode)
	}
}

func TestHoldCeilingAnswersWithoutARelease(t *testing.T) {
	s := newServer(time.Millisecond)
	s.holdCeiling = 50 * time.Millisecond
	srv := httptest.NewServer(s.handler())
	t.Cleanup(srv.Close)

	start := time.Now()
	completion := decodeCompletion(t, postChat(t, srv, `{
		"model": "m",
		"messages": [{"role": "user", "content": "HOLD never-released"}]
	}`, nil))
	if elapsed := time.Since(start); elapsed < 40*time.Millisecond {
		t.Errorf("a HOLD turn answered after %s, want the ceiling", elapsed)
	}
	if completion.Choices[0].Message.Content == nil || *completion.Choices[0].Message.Content != "stub answer" {
		t.Error("a HOLD turn past its ceiling answers normally")
	}
}

func TestToolMismatchIsRefused(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	resp := postChat(t, srv, `{
		"model": "m",
		"messages": [
			{"role": "user", "content": "TOOL"},
			{"role": "assistant", "content": null, "tool_calls": [{"id": "call_1", "type": "function", "function": {"name": "f", "arguments": "{}"}}]},
			{"role": "tool", "tool_call_id": "call_2", "content": "wrong"}
		],
		"tools": [{"type": "function", "function": {"name": "f", "parameters": {"type": "object"}}}]
	}`, nil)

	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
	var body struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	if body.Error.Type != "invalid_request_error" {
		t.Errorf("error type = %q, want invalid_request_error", body.Error.Type)
	}

	calls := callsFrom(t, srv)
	if len(calls) != 1 || calls[0].Reply != "error" {
		t.Fatalf("record = %+v, want one error reply", calls)
	}
	if calls[0].ToolCallID != "call_2" {
		t.Errorf("tool_call_id = %q, want call_2", calls[0].ToolCallID)
	}
	if len(calls[0].AssistantToolCallIDs) != 1 || calls[0].AssistantToolCallIDs[0] != "call_1" {
		t.Errorf("assistant ids = %v, want [call_1]", calls[0].AssistantToolCallIDs)
	}
}

func assistantCalling(ids ...string) chatMessage {
	calls := make([]struct {
		ID string `json:"id"`
	}, len(ids))
	for i := range ids {
		calls[i].ID = ids[i]
	}
	return chatMessage{Role: "assistant", ToolCalls: calls}
}

func toolAnswer(id string) chatMessage {
	return chatMessage{Role: "tool", ToolCallID: id}
}

func TestToolMismatchConsumesEachCallExactlyOnce(t *testing.T) {
	cases := []struct {
		name     string
		messages []chatMessage
		want     string
	}{
		{
			name:     "one answered turn",
			messages: []chatMessage{{Role: "user"}, assistantCalling("call_1"), toolAnswer("call_1")},
		},
		{
			name: "two answered turns",
			messages: []chatMessage{
				{Role: "user"}, assistantCalling("call_1"), toolAnswer("call_1"),
				{Role: "user"}, assistantCalling("call_2", "call_3"), toolAnswer("call_2"), toolAnswer("call_3"),
			},
		},
		{
			name:     "a duplicate answer",
			messages: []chatMessage{{Role: "user"}, assistantCalling("call_1"), toolAnswer("call_1"), toolAnswer("call_1")},
			want:     "does not answer",
		},
		{
			name:     "an unknown answer",
			messages: []chatMessage{{Role: "user"}, assistantCalling("call_1"), toolAnswer("call_2")},
			want:     "does not answer",
		},
		{
			name:     "a call left unanswered before a user message",
			messages: []chatMessage{{Role: "user"}, assistantCalling("call_1"), {Role: "user"}},
			want:     "has no tool result",
		},
		{
			name:     "a call left unanswered at the end",
			messages: []chatMessage{{Role: "user"}, assistantCalling("call_1")},
			want:     "has no tool result",
		},
		{
			name:     "a partial answer",
			messages: []chatMessage{{Role: "user"}, assistantCalling("call_1", "call_2"), toolAnswer("call_1")},
			want:     "has no tool result",
		},
		{
			name:     "a tool message with no assistant turn",
			messages: []chatMessage{{Role: "user"}, toolAnswer("call_1")},
			want:     "does not follow an assistant turn",
		},
		{
			name:     "a duplicated call id",
			messages: []chatMessage{{Role: "user"}, assistantCalling("call_1", "call_1")},
			want:     "duplicated",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := toolMismatch(tc.messages)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("toolMismatch = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("toolMismatch = %v, want an error containing %q", err, tc.want)
			}
		})
	}
}

func TestToolRoundTripRecordsIDsAndResult(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	completion := decodeCompletion(t, postChat(t, srv, `{
		"model": "m",
		"messages": [{"role": "user", "content": "TOOL weather"}],
		"tools": [{"type": "function", "function": {"name": "get_weather", "parameters": {"type": "object", "properties": {"city": {"type": "string"}}}}}]
	}`, nil))
	if len(completion.Choices) != 1 || len(completion.Choices[0].Message.ToolCalls) != 1 {
		t.Fatalf("first turn = %+v, want one tool call", completion.Choices)
	}
	issued := completion.Choices[0].Message.ToolCalls[0].ID
	if issued == "" {
		t.Fatal("the stub issued a tool call with no id")
	}

	postChat(t, srv, `{
		"model": "m",
		"messages": [
			{"role": "user", "content": "TOOL weather"},
			{"role": "assistant", "content": null, "tool_calls": [{"id": "`+issued+`", "type": "function", "function": {"name": "get_weather", "arguments": "{}"}}]},
			{"role": "tool", "tool_call_id": "`+issued+`", "content": "sunny-in-stub"}
		],
		"tools": [{"type": "function", "function": {"name": "get_weather", "parameters": {"type": "object"}}}]
	}`, nil)

	calls := callsFrom(t, srv)
	if len(calls) != 2 {
		t.Fatalf("calls = %d, want 2", len(calls))
	}
	if len(calls[0].IssuedToolCallIDs) != 1 || calls[0].IssuedToolCallIDs[0] != issued {
		t.Errorf("issued ids = %v, want [%s]", calls[0].IssuedToolCallIDs, issued)
	}
	second := calls[1]
	if second.FinalRole != "tool" {
		t.Errorf("final_role = %q, want tool", second.FinalRole)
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
}

func TestMalformedMediaDataURIIsRefused(t *testing.T) {
	cases := []struct {
		name    string
		kind    string
		content string
	}{
		{
			name:    "image_url no comma",
			kind:    "image_url",
			content: `{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64"}}]}`,
		},
		{
			name:    "image_url no base64 marker",
			kind:    "image_url",
			content: `{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png,AAAA"}}]}`,
		},
		{
			name:    "image_url invalid base64",
			kind:    "image_url",
			content: `{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,***"}}]}`,
		},
		{
			name:    "file no comma",
			kind:    "file",
			content: `{"role":"user","content":[{"type":"file","file":{"file_data":"data:application/pdf;base64"}}]}`,
		},
		{
			name:    "file no base64 marker",
			kind:    "file",
			content: `{"role":"user","content":[{"type":"file","file":{"file_data":"data:application/pdf,AAAA"}}]}`,
		},
		{
			name:    "file invalid base64",
			kind:    "file",
			content: `{"role":"user","content":[{"type":"file","file":{"file_data":"data:application/pdf;base64,***"}}]}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := stubServer(t, time.Millisecond)
			resp := postChat(t, srv, `{"model":"m","messages":[`+tc.content+`]}`, nil)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", resp.StatusCode)
			}
			var body struct {
				Error struct {
					Message string `json:"message"`
					Type    string `json:"type"`
				} `json:"error"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
				t.Fatalf("decode error body: %v", err)
			}
			if body.Error.Type != "invalid_request_error" {
				t.Errorf("error type = %q, want invalid_request_error", body.Error.Type)
			}
			if !strings.Contains(body.Error.Message, tc.kind) {
				t.Errorf("error message = %q, want it to name the %s part", body.Error.Message, tc.kind)
			}
			calls := callsFrom(t, srv)
			if len(calls) != 1 || calls[0].Reply != "error" {
				t.Fatalf("record = %+v, want one error reply", calls)
			}
		})
	}
}

func TestFailMarkerIsAnOpenAIError(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	resp := postChat(t, srv, `{
		"model": "m",
		"messages": [{"role": "user", "content": "FAIL please"}]
	}`, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
	var body struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	if body.Error.Type != "invalid_request_error" || body.Error.Message == "" {
		t.Errorf("error = %+v, want an OpenAI-shaped error", body.Error)
	}
	calls := callsFrom(t, srv)
	if len(calls) != 1 || calls[0].Reply != "error" {
		t.Fatalf("record = %+v, want one error reply", calls)
	}
}

func TestLengthFinishReason(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	completion := decodeCompletion(t, postChat(t, srv, `{
		"model": "m",
		"messages": [{"role": "user", "content": "LENGTH please"}]
	}`, nil))
	if completion.Choices[0].FinishReason != "length" {
		t.Errorf("finish_reason = %q, want length", completion.Choices[0].FinishReason)
	}
}

func callsFrom(t *testing.T, srv *httptest.Server) []record {
	t.Helper()
	resp, err := http.Get(srv.URL + "/calls")
	if err != nil {
		t.Fatalf("get calls: %v", err)
	}
	defer resp.Body.Close()
	var body struct {
		Calls []record `json:"calls"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode calls: %v", err)
	}
	return body.Calls
}

func TestNonPostChatIsRefused(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	resp, err := http.Get(srv.URL + "/v1/chat/completions")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want 405", resp.StatusCode)
	}
}

func TestMultimodalContentRecordsDescriptors(t *testing.T) {
	srv := stubServer(t, time.Millisecond)
	png := []byte("\x89PNG\r\n\x1a\nstub-png")
	pdf := []byte("%PDF-1.7\nstub-pdf\n")
	pngB64 := base64.StdEncoding.EncodeToString(png)
	pdfB64 := base64.StdEncoding.EncodeToString(pdf)
	postChat(t, srv, fmt.Sprintf(`{
		"model": "contract-model",
		"messages": [{"role": "user", "content": [
			{"type": "text", "text": "describe these"},
			{"type": "image_url", "image_url": {"url": "data:image/png;base64,%s"}},
			{"type": "file", "file": {"filename": "document-1.pdf", "file_data": "data:application/pdf;base64,%s"}}
		]}]
	}`, pngB64, pdfB64), nil)

	calls := callsFrom(t, srv)
	if len(calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(calls))
	}
	got := calls[0]
	if got.LastUserText != "describe these" {
		t.Errorf("last_user_text = %q, want the text part only", got.LastUserText)
	}
	if len(got.Media) != 2 {
		t.Fatalf("media = %+v, want two descriptors", got.Media)
	}
	pngSum := sha256.Sum256(png)
	pdfSum := sha256.Sum256(pdf)
	want := []mediaDescriptor{
		{Kind: "image", MediaType: "image/png", Size: len(png), SHA256: hex.EncodeToString(pngSum[:])},
		{Kind: "document", MediaType: "application/pdf", Size: len(pdf), SHA256: hex.EncodeToString(pdfSum[:])},
	}
	for i, descriptor := range want {
		if got.Media[i] != descriptor {
			t.Errorf("media[%d] = %+v, want %+v", i, got.Media[i], descriptor)
		}
	}
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal record: %v", err)
	}
	if strings.Contains(string(encoded), pngB64) || strings.Contains(string(encoded), pdfB64) {
		t.Errorf("record carries media bytes: %s", encoded)
	}
}

func TestExampleHandlesUnionsAndUntypedObjects(t *testing.T) {
	cases := []struct {
		name   string
		schema string
		want   any
	}{
		{"anyOf", `{"anyOf": [{"type": "boolean"}, {"type": "string"}]}`, true},
		{"allOf", `{"allOf": [{"type": "object", "properties": {"a": {"type": "string"}}}, {"type": "object", "properties": {"b": {"type": "integer"}}}]}`, map[string]any{"a": "stub", "b": 1}},
		{"const", `{"const": "fixed"}`, "fixed"},
		{"nullable type list", `{"type": ["null", "string"]}`, "stub"},
		{"unreadable", `[]`, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := example(json.RawMessage(tc.schema))
			encoded, _ := json.Marshal(got)
			want, _ := json.Marshal(tc.want)
			if !bytes.Equal(encoded, want) {
				t.Errorf("example(%s) = %s, want %s", tc.schema, encoded, want)
			}
		})
	}
}
