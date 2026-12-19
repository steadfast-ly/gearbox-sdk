// Command stub is the reference provider stub for the Gearbox contract suite.
//
// It serves the OpenAI-compatible, Anthropic-compatible and Bedrock Converse
// surfaces contract/README.md specifies, so the public repository owns both
// halves of the live test contract: the scenarios in contract/go and
// contract/python, and the provider they run against.
package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultAddr = "127.0.0.1:8099"
	// defaultSlowDelay is what a SLOW turn costs. It is longer than the suite's
	// wait deadlines and shorter than a test's patience.
	defaultSlowDelay = 2 * time.Second
	// defaultHoldCeiling bounds a HOLD turn nobody releases, so a forgotten
	// hold cannot outlive its test.
	defaultHoldCeiling = 60 * time.Second
	maxRequestBytes    = 1 << 20
	// minSlowDelayMS is the floor the suite's cancellation scenarios need: they
	// cancel a SLOW turn after at most 400 ms, so it must still be running.
	minSlowDelayMS = 1000
)

func main() {
	addr := flag.String("addr", envOr("GEARBOX_STUB_ADDR", defaultAddr), "listen address")
	tlsAddr := flag.String("tls-addr", envOr("GEARBOX_STUB_TLS_ADDR", ""), "TLS listen address")
	tlsCert := flag.String("tls-cert", envOr("GEARBOX_STUB_TLS_CERT", ""), "TLS certificate file")
	tlsKey := flag.String("tls-key", envOr("GEARBOX_STUB_TLS_KEY", ""), "TLS key file")
	flag.Parse()

	delay, err := parseSlowDelay(os.Getenv("GEARBOX_STUB_SLOW_MS"))
	if err != nil {
		log.Fatalf("stub: %v", err)
	}

	s := newServer(delay)
	handler := s.handler()
	if *tlsAddr != "" {
		if *tlsCert == "" || *tlsKey == "" {
			log.Fatalf("stub: -tls-addr needs -tls-cert and -tls-key")
		}
		ln, err := newTLSListener(*tlsAddr, *tlsCert, *tlsKey)
		if err != nil {
			log.Fatalf("stub: %v", err)
		}
		log.Printf("stub: TLS listening on %s", ln.Addr())
		go func() {
			if err := http.Serve(ln, handler); err != nil {
				log.Fatalf("stub: TLS serve: %v", err)
			}
		}()
	}
	log.Printf("stub: listening on %s (pid %d, SLOW turns take %s)", *addr, os.Getpid(), delay)
	if err := http.ListenAndServe(*addr, handler); err != nil {
		log.Fatalf("stub: %v", err)
	}
}

// newTLSListener loads the server certificate and binds the TLS listener.
func newTLSListener(addr, certFile, keyFile string) (net.Listener, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("load TLS certificate: %w", err)
	}
	return tls.Listen("tcp", addr, &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	})
}

// parseSlowDelay reads GEARBOX_STUB_SLOW_MS. The floor is part of the contract
// with the suite, not a tuning knob: a turn that finishes before the client
// cancels it cannot prove that cancellation was sent.
func parseSlowDelay(raw string) (time.Duration, error) {
	if raw == "" {
		return defaultSlowDelay, nil
	}
	ms, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("GEARBOX_STUB_SLOW_MS %q is not an integer", raw)
	}
	if ms < minSlowDelayMS {
		return 0, fmt.Errorf(
			"GEARBOX_STUB_SLOW_MS %d is below the %d ms floor the contract suite requires: "+
				"its cancellation scenarios must cancel a SLOW turn that is still running",
			ms, minSlowDelayMS)
	}
	return time.Duration(ms) * time.Millisecond, nil
}

func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

// record is one provider request the stub answered, as GET /calls reports it.
// It never carries the Authorization header itself, only its digest.
type record struct {
	Index                int               `json:"index"`
	Route                string            `json:"route"`
	Stream               bool              `json:"stream"`
	TLS                  bool              `json:"tls"`
	AuthorizationSHA256  string            `json:"authorization_sha256"`
	APIKeySHA256         string            `json:"api_key_sha256,omitempty"`
	Model                string            `json:"model"`
	LastUserText         string            `json:"last_user_text"`
	FinalRole            string            `json:"final_role"`
	ToolNames            []string          `json:"tool_names"`
	AssistantToolCallIDs []string          `json:"assistant_tool_call_ids"`
	IssuedToolCallIDs    []string          `json:"issued_tool_call_ids"`
	ToolCallID           string            `json:"tool_call_id"`
	ToolResult           string            `json:"tool_result"`
	Media                []mediaDescriptor `json:"media"`
	Hold                 bool              `json:"hold"`
	ResponseFormatType   string            `json:"response_format_type"`
	DelayMS              int               `json:"delay_ms"`
	Reply                string            `json:"reply"`
	CreatedAt            string            `json:"created_at"`
}

// newRecord starts a call record with the route, stream flag and whether the
// request arrived over TLS.
func newRecord(r *http.Request, route string, stream bool) record {
	return record{
		Route:  route,
		Stream: stream,
		TLS:    r.TLS != nil,
	}
}

// mediaDescriptor is what one image or file content part carried: its kind,
// media type, decoded size and digest. The bytes are never recorded.
type mediaDescriptor struct {
	Kind      string `json:"kind"`
	MediaType string `json:"media_type"`
	Size      int    `json:"size"`
	SHA256    string `json:"sha256"`
}

type contentPart struct {
	Type     string        `json:"type"`
	ImageURL *imageURLPart `json:"image_url"`
	File     *filePart     `json:"file"`
}

type imageURLPart struct {
	URL string `json:"url"`
}

type filePart struct {
	FileData string `json:"file_data"`
}

type server struct {
	slowDelay time.Duration
	now       func() time.Time

	mu    sync.Mutex
	calls []record

	claimMu sync.Mutex
	claimed map[string]bool

	holdMu      sync.Mutex
	released    map[string]bool
	holdChanged chan struct{}
	holdCeiling time.Duration
}

func newServer(slowDelay time.Duration) *server {
	return &server{
		slowDelay:   slowDelay,
		now:         time.Now,
		claimed:     map[string]bool{},
		released:    map[string]bool{},
		holdChanged: make(chan struct{}),
		holdCeiling: defaultHoldCeiling,
	}
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", s.handleChat)
	mux.HandleFunc("/v1/messages", s.handleMessages)
	mux.HandleFunc("/model/", s.handleBedrock)
	mux.HandleFunc("/calls", s.handleCalls)
	mux.HandleFunc("/release", s.handleRelease)
	mux.HandleFunc("/healthz", s.handleHealth)
	return mux
}

type chatMessage struct {
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	ToolCalls []struct {
		ID string `json:"id"`
	} `json:"tool_calls"`
	ToolCallID string `json:"tool_call_id"`
}

type chatTool struct {
	Type     string `json:"type"`
	Function struct {
		Name       string          `json:"name"`
		Parameters json.RawMessage `json:"parameters"`
	} `json:"function"`
}

type chatRequest struct {
	Model          string        `json:"model"`
	Messages       []chatMessage `json:"messages"`
	Tools          []chatTool    `json:"tools"`
	ResponseFormat *struct {
		Type       string `json:"type"`
		JSONSchema *struct {
			Name   string          `json:"name"`
			Schema json.RawMessage `json:"schema"`
			Strict bool            `json:"strict"`
		} `json:"json_schema"`
	} `json:"response_format"`
}

type chatCompletion struct {
	ID      string   `json:"id"`
	Object  string   `json:"object"`
	Created int64    `json:"created"`
	Model   string   `json:"model"`
	Choices []choice `json:"choices"`
	Usage   usage    `json:"usage"`
}

type choice struct {
	Index        int     `json:"index"`
	Message      message `json:"message"`
	FinishReason string  `json:"finish_reason"`
}

type message struct {
	Role      string     `json:"role"`
	Content   *string    `json:"content"`
	ToolCalls []toolCall `json:"tool_calls,omitempty"`
}

type toolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function functionCall `json:"function"`
}

type functionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

func (s *server) handleChat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBytes+1))
	if err != nil {
		http.Error(w, "read request", http.StatusBadRequest)
		return
	}
	if len(body) > maxRequestBytes {
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		return
	}
	var req chatRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}

	last := lastMessage(req.Messages)
	lastUser := lastUserMessage(req.Messages)
	toolName, toolSchema := firstTool(req.Tools)
	formatType := ""
	if req.ResponseFormat != nil {
		formatType = req.ResponseFormat.Type
	}
	assistantIDs, toolCallID, toolResult := toolTurn(req.Messages)
	mismatch := toolMismatch(req.Messages)
	media, mediaErr := requestMedia(req.Messages)

	reply := "text"
	var content any
	delay := time.Duration(0)
	hold := false
	switch {
	case mismatch != nil:
		reply = "error"
	case mediaErr != nil:
		reply = "error"
	case last.role == "user" && strings.Contains(last.text, "HOLD"):
		hold = true
		content = "stub answer"
	case last.role == "user" && strings.Contains(last.text, "FAIL"):
		reply = "error"
	case last.role == "user" && strings.Contains(last.text, "SLOW"):
		delay = s.slowDelay
		content = "stub answer"
	case last.role == "user" && strings.Contains(last.text, "TOOL") && toolName != "":
		reply = "tool_call"
	case last.role == "user" && strings.Contains(last.text, "LENGTH"):
		reply = "length"
		content = "stub answer"
	case formatType == "json_schema" && req.ResponseFormat.JSONSchema != nil:
		reply = "json"
		content = example(req.ResponseFormat.JSONSchema.Schema)
	default:
		content = "stub answer"
	}

	recorded := newRecord(r, "/v1/chat/completions", false)
	recorded.AuthorizationSHA256 = sha256Hex(r.Header.Get("Authorization"))
	recorded.Model = req.Model
	recorded.LastUserText = lastUser.text
	recorded.FinalRole = last.role
	recorded.ToolNames = toolNames(req.Tools)
	recorded.AssistantToolCallIDs = assistantIDs
	recorded.ToolCallID = toolCallID
	recorded.ToolResult = toolResult
	recorded.Media = media
	recorded.Hold = hold
	recorded.ResponseFormatType = formatType
	recorded.DelayMS = int(delay / time.Millisecond)
	recorded.Reply = reply
	recorded.CreatedAt = s.now().UTC().Format(time.RFC3339Nano)
	index := s.append(recorded)

	var calls []toolCall
	if reply == "tool_call" {
		args := "{}"
		if len(toolSchema) > 0 {
			if encoded, err := json.Marshal(example(toolSchema)); err == nil {
				args = string(encoded)
			}
		}
		calls = []toolCall{{
			ID:       fmt.Sprintf("call_stub_%d", index),
			Type:     "function",
			Function: functionCall{Name: toolName, Arguments: args},
		}}
		issued := make([]string, 0, len(calls))
		for _, call := range calls {
			issued = append(issued, call.ID)
		}
		s.setIssued(index, issued)
	}

	if reply == "error" {
		message := "the stub's FAIL marker"
		if mismatch != nil {
			message = mismatch.Error()
		} else if mediaErr != nil {
			message = mediaErr.Error()
		}
		writeOpenAIError(w, http.StatusBadRequest, message)
		return
	}
	if hold {
		s.waitRelease(r.Context(), last.text)
		if r.Context().Err() != nil {
			return
		}
	}
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
	}

	completion := chatCompletion{
		ID:      fmt.Sprintf("chatcmpl-stub-%d", index),
		Object:  "chat.completion",
		Created: s.now().Unix(),
		Model:   req.Model,
		Usage:   usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
	}
	switch reply {
	case "tool_call":
		completion.Choices = []choice{{
			Index:        0,
			Message:      message{Role: "assistant", ToolCalls: calls},
			FinishReason: "tool_calls",
		}}
	case "json":
		text := "null"
		if encoded, err := json.Marshal(content); err == nil {
			text = string(encoded)
		}
		completion.Choices = []choice{{
			Index:        0,
			Message:      message{Role: "assistant", Content: &text},
			FinishReason: "stop",
		}}
	case "length":
		text := content.(string)
		completion.Choices = []choice{{
			Index:        0,
			Message:      message{Role: "assistant", Content: &text},
			FinishReason: "length",
		}}
	default:
		text := content.(string)
		completion.Choices = []choice{{
			Index:        0,
			Message:      message{Role: "assistant", Content: &text},
			FinishReason: "stop",
		}}
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(completion); err != nil {
		log.Printf("stub: write response: %v", err)
	}
}

func (s *server) handleCalls(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.mu.Lock()
	calls := append([]record(nil), s.calls...)
	s.mu.Unlock()
	if calls == nil {
		calls = []record{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"calls": calls})
}

func (s *server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"pid": os.Getpid()})
}

// handleRelease releases the HOLD turns carrying the query's marker. Releases
// are sticky: a later turn with the same marker answers at once, while a turn
// with another marker keeps waiting. The suite releases each test's own marker
// in cleanup, so one test cannot open another's hold.
func (s *server) handleRelease(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	marker := r.URL.Query().Get("marker")
	if marker == "" {
		http.Error(w, "release needs a marker", http.StatusBadRequest)
		return
	}
	s.release(marker)
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) release(marker string) {
	s.holdMu.Lock()
	s.released[marker] = true
	close(s.holdChanged)
	s.holdChanged = make(chan struct{})
	s.holdMu.Unlock()
}

// waitRelease holds a turn until a released marker appears in its text, the
// request is cancelled, or the ceiling expires. The ceiling is a safety net:
// a released turn answers normally, and a forgotten one cannot outlive its
// test.
func (s *server) waitRelease(ctx context.Context, text string) {
	timer := time.NewTimer(s.holdCeiling)
	defer timer.Stop()
	for {
		s.holdMu.Lock()
		released := s.markerReleased(text)
		changed := s.holdChanged
		s.holdMu.Unlock()
		if released {
			return
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return
		case <-timer.C:
			return
		}
	}
}

// markerReleased reports whether text carries a released marker. The caller
// holds holdMu.
func (s *server) markerReleased(text string) bool {
	for marker := range s.released {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

func (s *server) setIssued(index int, ids []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if index > 0 && index <= len(s.calls) {
		s.calls[index-1].IssuedToolCallIDs = ids
	}
}

// toolMismatch applies OpenAI's rule: each assistant tool call is answered
// exactly once by the tool messages that immediately follow it, and no tool
// message appears without an assistant turn that called it. A duplicate
// answer, or a call left unanswered before the next non-tool message or the
// end of the history, is a 400.
func toolMismatch(messages []chatMessage) error {
	for i := 0; i < len(messages); i++ {
		switch messages[i].Role {
		case "tool":
			return fmt.Errorf(
				"tool message %q does not follow an assistant turn", messages[i].ToolCallID)
		case "assistant":
			if len(messages[i].ToolCalls) == 0 {
				continue
			}
			outstanding := make(map[string]bool, len(messages[i].ToolCalls))
			for _, call := range messages[i].ToolCalls {
				if call.ID == "" {
					return fmt.Errorf("an assistant tool call has no id")
				}
				if outstanding[call.ID] {
					return fmt.Errorf("assistant tool call id %q is duplicated", call.ID)
				}
				outstanding[call.ID] = true
			}
			j := i + 1
			for ; j < len(messages) && messages[j].Role == "tool"; j++ {
				id := messages[j].ToolCallID
				if !outstanding[id] {
					return fmt.Errorf(
						"tool message %q does not answer a tool call from the preceding assistant turn",
						id)
				}
				delete(outstanding, id)
			}
			for id := range outstanding {
				return fmt.Errorf("assistant tool call %q has no tool result", id)
			}
			i = j - 1
		}
	}
	return nil
}

// toolTurn reports the ids the immediately preceding assistant turn carried,
// and the final tool message's id and result content.
func toolTurn(messages []chatMessage) ([]string, string, string) {
	if len(messages) == 0 || messages[len(messages)-1].Role != "tool" {
		return nil, "", ""
	}
	i := len(messages) - 1
	for i >= 0 && messages[i].Role == "tool" {
		i--
	}
	var ids []string
	if i >= 0 && messages[i].Role == "assistant" {
		for _, call := range messages[i].ToolCalls {
			ids = append(ids, call.ID)
		}
	}
	last := messages[len(messages)-1]
	return ids, last.ToolCallID, contentText(last.Content)
}

func writeOpenAIError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    "invalid_request_error",
			"param":   nil,
			"code":    nil,
		},
	})
}

func (s *server) append(rec record) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec.Index = len(s.calls) + 1
	s.calls = append(s.calls, rec)
	return rec.Index
}

type messageTurn struct {
	role string
	text string
}

// lastMessage is the message the stub answers: the final entry in the request,
// whatever its role. A tool result ends a round trip, so the turn after one is
// answered as text (or as structured output) rather than with another call.
func lastMessage(messages []chatMessage) messageTurn {
	if len(messages) == 0 {
		return messageTurn{}
	}
	last := messages[len(messages)-1]
	return messageTurn{role: last.Role, text: contentText(last.Content)}
}

// lastUserMessage is the last message with role "user": the prompt a test
// tags, which survives a tool round trip's tool result.
func lastUserMessage(messages []chatMessage) messageTurn {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			return messageTurn{role: "user", text: contentText(messages[i].Content)}
		}
	}
	return messageTurn{}
}

// requestMedia collects the image and file content parts of every message in
// the request, in message order.
func requestMedia(messages []chatMessage) ([]mediaDescriptor, error) {
	media := make([]mediaDescriptor, 0)
	for _, m := range messages {
		partMedia, err := contentMedia(m.Content)
		if err != nil {
			return nil, err
		}
		media = append(media, partMedia...)
	}
	return media, nil
}

func contentMedia(raw json.RawMessage) ([]mediaDescriptor, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var parts []contentPart
	if json.Unmarshal(raw, &parts) != nil {
		return nil, nil
	}
	media := make([]mediaDescriptor, 0)
	for _, part := range parts {
		switch part.Type {
		case "image_url":
			if part.ImageURL == nil {
				continue
			}
			d, ok, err := descriptorFromDataURI("image", part.ImageURL.URL)
			if err != nil {
				return nil, fmt.Errorf("image_url part: %w", err)
			}
			if ok {
				media = append(media, d)
			}
		case "file":
			if part.File == nil {
				continue
			}
			d, ok, err := descriptorFromDataURI("document", part.File.FileData)
			if err != nil {
				return nil, fmt.Errorf("file part: %w", err)
			}
			if ok {
				media = append(media, d)
			}
		}
	}
	return media, nil
}

func descriptorFromDataURI(kind, uri string) (mediaDescriptor, bool, error) {
	rest, ok := strings.CutPrefix(uri, "data:")
	if !ok {
		return mediaDescriptor{}, false, nil
	}
	header, payload, ok := strings.Cut(rest, ",")
	if !ok {
		return mediaDescriptor{}, false, fmt.Errorf("malformed data URI: no comma")
	}
	if !strings.HasSuffix(header, ";base64") {
		return mediaDescriptor{}, false, fmt.Errorf("malformed data URI: missing ;base64")
	}
	raw, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return mediaDescriptor{}, false, fmt.Errorf("malformed data URI: invalid base64: %w", err)
	}
	sum := sha256.Sum256(raw)
	return mediaDescriptor{
		Kind:      kind,
		MediaType: strings.TrimSuffix(header, ";base64"),
		Size:      len(raw),
		SHA256:    hex.EncodeToString(sum[:]),
	}, true, nil
}

func contentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) == nil {
		var b strings.Builder
		for _, part := range parts {
			b.WriteString(part.Text)
		}
		return b.String()
	}
	return ""
}

func firstTool(tools []chatTool) (string, json.RawMessage) {
	for _, tool := range tools {
		if tool.Type == "" || tool.Type == "function" {
			if tool.Function.Name != "" {
				return tool.Function.Name, tool.Function.Parameters
			}
		}
	}
	return "", nil
}

func toolNames(tools []chatTool) []string {
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		if tool.Function.Name != "" {
			names = append(names, tool.Function.Name)
		}
	}
	return names
}

func sha256Hex(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func apiKeyDigest(value string) string {
	if value == "" {
		return ""
	}
	return sha256Hex(value)
}
