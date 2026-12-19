package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	bedrockStubText      = "stub answer"
	bedrockInputTokens   = 10
	bedrockOutputTokens  = 5
	bedrockContentType   = "application/vnd.amazon.eventstream"
	bedrockEventType     = "event"
	bedrockExceptionType = "exception"
)

var bedrockTextChunks = []string{"stub ", "answer"}

const (
	bedrockEventMessageStart      = "messageStart"
	bedrockEventContentBlockStart = "contentBlockStart"
	bedrockEventContentBlockDelta = "contentBlockDelta"
	bedrockEventContentBlockStop  = "contentBlockStop"
	bedrockEventMessageStop       = "messageStop"
	bedrockEventMetadata          = "metadata"
	bedrockExceptionThrottling    = "throttlingException"
)

type bedrockMessage struct {
	Role    string                `json:"role"`
	Content []bedrockContentBlock `json:"content"`
}

type bedrockContentBlock struct {
	Text       *string                 `json:"text"`
	ToolUse    *bedrockToolUseBlock    `json:"toolUse"`
	ToolResult *bedrockToolResultBlock `json:"toolResult"`
	Image      *bedrockMediaBlock      `json:"image"`
	Document   *bedrockMediaBlock      `json:"document"`
}

type bedrockToolUseBlock struct {
	ToolUseID string          `json:"toolUseId"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
}

type bedrockToolResultBlock struct {
	ToolUseID string                `json:"toolUseId"`
	Content   []bedrockContentBlock `json:"content"`
	Status    string                `json:"status"`
}

type bedrockMediaBlock struct {
	Format string `json:"format"`
	Name   string `json:"name"`
	Source struct {
		Bytes string `json:"bytes"`
	} `json:"source"`
}

type bedrockRequest struct {
	Messages   []bedrockMessage   `json:"messages"`
	ToolConfig *bedrockToolConfig `json:"toolConfig"`
}

type bedrockToolConfig struct {
	Tools []bedrockToolEntry `json:"tools"`
}

type bedrockToolEntry struct {
	ToolSpec *bedrockToolSpec `json:"toolSpec"`
}

type bedrockToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

func (s *server) handleBedrock(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	model, stream, ok := parseBedrockPath(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBytes+1))
	if err != nil {
		writeBedrockError(w, http.StatusBadRequest, "read request")
		return
	}
	if len(body) > maxRequestBytes {
		writeBedrockError(w, http.StatusRequestEntityTooLarge, "request too large")
		return
	}
	var req bedrockRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeBedrockError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	lastUser := bedrockLastUserText(req.Messages)
	markers := parseStreamMarkers(bedrockFinalText(req.Messages))
	assistantIDs, toolCallID, toolResult := bedrockToolTurn(req.Messages)
	media, err := bedrockRequestMedia(req.Messages)
	if err != nil {
		writeBedrockError(w, http.StatusBadRequest, err.Error())
		return
	}
	toolName, toolSchema := bedrockFirstTool(req.ToolConfig)
	toolCall := markers.Tool && toolName != ""
	reply := "text"
	if toolCall {
		reply = "tool_call"
	}

	hold, faultError, faultCut := false, false, false
	if stream {
		if markers.HoldID != "" {
			hold = s.claim("STREAM_HOLD:" + markers.HoldID)
		}
		if markers.ErrorID != "" {
			faultError = s.claim("STREAM_ERROR:" + markers.ErrorID)
		}
		if markers.CutID != "" {
			faultCut = s.claim("STREAM_CUT:" + markers.CutID)
		}
	}

	recorded := newRecord(r, r.URL.Path, stream)
	recorded.AuthorizationSHA256 = sha256Hex(r.Header.Get("Authorization"))
	recorded.APIKeySHA256 = apiKeyDigest(r.Header.Get("X-Api-Key"))
	recorded.Model = model
	recorded.LastUserText = lastUser
	recorded.FinalRole = bedrockFinalRole(req.Messages)
	recorded.ToolNames = bedrockToolNames(req.ToolConfig)
	recorded.AssistantToolCallIDs = assistantIDs
	recorded.ToolCallID = toolCallID
	recorded.ToolResult = toolResult
	recorded.Media = media
	recorded.Hold = hold
	recorded.DelayMS = int(markers.Pause / time.Millisecond)
	recorded.Reply = reply
	recorded.CreatedAt = s.now().UTC().Format(time.RFC3339Nano)
	index := s.append(recorded)
	toolID := fmt.Sprintf("call_stub_%d", index)
	if toolCall {
		s.setIssued(index, []string{toolID})
	}

	if !stream {
		writeBedrockResponse(w, toolCall, toolID, toolName, toolSchema)
		return
	}
	s.streamBedrock(w, r, bedrockStreamPlan{
		index:      index,
		toolCall:   toolCall,
		toolID:     toolID,
		toolName:   toolName,
		toolSchema: toolSchema,
		markers:    markers,
		hold:       hold,
		faultError: faultError,
		faultCut:   faultCut,
		holdText:   lastUser,
	})
}

func parseBedrockPath(path string) (string, bool, bool) {
	rest, ok := strings.CutPrefix(path, "/model/")
	if !ok {
		return "", false, false
	}
	switch {
	case strings.HasSuffix(rest, "/converse-stream"):
		model := strings.TrimSuffix(rest, "/converse-stream")
		return model, true, model != ""
	case strings.HasSuffix(rest, "/converse"):
		model := strings.TrimSuffix(rest, "/converse")
		return model, false, model != ""
	}
	return "", false, false
}

type bedrockStreamPlan struct {
	index      int
	toolCall   bool
	toolID     string
	toolName   string
	toolSchema json.RawMessage
	markers    streamMarkers
	hold       bool
	faultError bool
	faultCut   bool
	holdText   string
}

func (s *server) streamBedrock(w http.ResponseWriter, r *http.Request, plan bedrockStreamPlan) {
	ctx := r.Context()
	ew := newEventStreamWriter(w)
	if err := ew.silence(ctx, plan.markers.Silence); err != nil {
		return
	}
	if ew.event(bedrockEventMessageStart, map[string]any{"role": "assistant"}) != nil {
		return
	}

	stopReason := "end_turn"
	var deltas []map[string]any
	if plan.toolCall {
		stopReason = "tool_use"
		if ew.event(bedrockEventContentBlockStart, map[string]any{
			"contentBlockIndex": 0,
			"start": map[string]any{
				"toolUse": map[string]any{"toolUseId": plan.toolID, "name": plan.toolName},
			},
		}) != nil {
			return
		}
		for _, fragment := range splitFragments(string(anthropicToolInput(plan.toolSchema))) {
			deltas = append(deltas, map[string]any{
				"contentBlockIndex": 0,
				"delta":             map[string]any{"toolUse": map[string]any{"input": fragment}},
			})
		}
	} else {
		for _, chunk := range bedrockTextChunks {
			deltas = append(deltas, map[string]any{
				"contentBlockIndex": 0,
				"delta":             map[string]any{"text": chunk},
			})
		}
	}

	if ew.event(bedrockEventContentBlockDelta, deltas[0]) != nil {
		return
	}
	if !sleepContext(ctx, plan.markers.Pause) {
		return
	}
	if plan.hold {
		s.waitRelease(ctx, plan.holdText)
		if ctx.Err() != nil {
			return
		}
	}
	if plan.faultError {
		_ = ew.exception(bedrockExceptionThrottling, map[string]any{
			"message": "the stub's STREAM_ERROR marker",
		})
		return
	}
	if plan.faultCut {
		return
	}

	for _, delta := range deltas[1:] {
		if ew.event(bedrockEventContentBlockDelta, delta) != nil {
			return
		}
	}
	if ew.event(bedrockEventContentBlockStop, map[string]any{"contentBlockIndex": 0}) != nil {
		return
	}
	if ew.event(bedrockEventMessageStop, map[string]any{"stopReason": stopReason}) != nil {
		return
	}
	_ = ew.event(bedrockEventMetadata, map[string]any{
		"usage": map[string]any{
			"inputTokens":  bedrockInputTokens,
			"outputTokens": bedrockOutputTokens,
			"totalTokens":  bedrockInputTokens + bedrockOutputTokens,
		},
		"metrics": map[string]any{"latencyMs": 0},
	})
}

func writeBedrockResponse(w http.ResponseWriter, toolCall bool, toolID, toolName string, toolSchema json.RawMessage) {
	content := []any{map[string]any{"text": bedrockStubText}}
	stopReason := "end_turn"
	if toolCall {
		content = []any{map[string]any{
			"toolUse": map[string]any{
				"toolUseId": toolID,
				"name":      toolName,
				"input":     json.RawMessage(anthropicToolInput(toolSchema)),
			},
		}}
		stopReason = "tool_use"
	}
	writeBedrockJSON(w, http.StatusOK, map[string]any{
		"output": map[string]any{
			"message": map[string]any{"role": "assistant", "content": content},
		},
		"stopReason": stopReason,
		"usage": map[string]any{
			"inputTokens":  bedrockInputTokens,
			"outputTokens": bedrockOutputTokens,
			"totalTokens":  bedrockInputTokens + bedrockOutputTokens,
		},
	})
}

func writeBedrockError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("X-Amzn-Errortype", "ValidationException")
	writeBedrockJSON(w, status, map[string]any{"message": message})
}

func writeBedrockJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

type eventStreamWriter struct {
	w http.ResponseWriter
	f http.Flusher
}

func newEventStreamWriter(w http.ResponseWriter) *eventStreamWriter {
	w.Header().Set("Content-Type", bedrockContentType)
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	f, _ := w.(http.Flusher)
	return &eventStreamWriter{w: w, f: f}
}

func (s *eventStreamWriter) event(eventType string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return s.frame(bedrockEventType, eventType, data)
}

func (s *eventStreamWriter) exception(exceptionType string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return s.frame(bedrockExceptionType, exceptionType, data)
}

func (s *eventStreamWriter) frame(messageType, eventType string, payload []byte) error {
	if _, err := s.w.Write(encodeEventFrame(messageType, eventType, payload)); err != nil {
		return err
	}
	if s.f != nil {
		s.f.Flush()
	}
	return nil
}

func (s *eventStreamWriter) silence(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	deadline := time.Now().Add(d)
	for {
		if err := s.event("ping", map[string]any{}); err != nil {
			return err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil
		}
		if !sleepContext(ctx, min(remaining, time.Second)) {
			return ctx.Err()
		}
	}
}

// encodeEventFrame builds one AWS event-stream frame with a prelude CRC and a
// message CRC, both IEEE over the bytes the protocol names.
func encodeEventFrame(messageType, eventType string, payload []byte) []byte {
	headers := make([]byte, 0, 128)
	headers = appendEventHeader(headers, ":message-type", messageType)
	if messageType == bedrockExceptionType {
		headers = appendEventHeader(headers, ":exception-type", eventType)
	} else {
		headers = appendEventHeader(headers, ":event-type", eventType)
	}
	headers = appendEventHeader(headers, ":content-type", "application/json")

	total := 16 + len(headers) + len(payload)
	frame := make([]byte, 0, total)
	frame = binary.BigEndian.AppendUint32(frame, uint32(total))
	frame = binary.BigEndian.AppendUint32(frame, uint32(len(headers)))
	frame = binary.BigEndian.AppendUint32(frame, crc32.ChecksumIEEE(frame[:8]))
	frame = append(frame, headers...)
	frame = append(frame, payload...)
	frame = binary.BigEndian.AppendUint32(frame, crc32.ChecksumIEEE(frame))
	return frame
}

func appendEventHeader(buf []byte, name, value string) []byte {
	buf = append(buf, byte(len(name)))
	buf = append(buf, name...)
	buf = append(buf, 7)
	buf = binary.BigEndian.AppendUint16(buf, uint16(len(value)))
	buf = append(buf, value...)
	return buf
}

func bedrockFinalText(messages []bedrockMessage) string {
	if len(messages) == 0 {
		return ""
	}
	last := messages[len(messages)-1]
	if last.Role != "user" {
		return ""
	}
	return bedrockMessageText(last)
}

func bedrockLastUserText(messages []bedrockMessage) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != "user" {
			continue
		}
		if text := bedrockMessageText(messages[i]); text != "" {
			return text
		}
	}
	return ""
}

func bedrockMessageText(message bedrockMessage) string {
	var b strings.Builder
	for _, block := range message.Content {
		if block.Text != nil {
			b.WriteString(*block.Text)
		}
	}
	return b.String()
}

func bedrockToolTurn(messages []bedrockMessage) ([]string, string, string) {
	if len(messages) == 0 || messages[len(messages)-1].Role != "user" {
		return nil, "", ""
	}
	var result *bedrockToolResultBlock
	for i := range messages[len(messages)-1].Content {
		if messages[len(messages)-1].Content[i].ToolResult != nil {
			result = messages[len(messages)-1].Content[i].ToolResult
		}
	}
	if result == nil {
		return nil, "", ""
	}
	var ids []string
	if len(messages) >= 2 && messages[len(messages)-2].Role == "assistant" {
		for _, block := range messages[len(messages)-2].Content {
			if block.ToolUse != nil && block.ToolUse.ToolUseID != "" {
				ids = append(ids, block.ToolUse.ToolUseID)
			}
		}
	}
	return ids, result.ToolUseID, bedrockToolResultText(result)
}

func bedrockToolResultText(result *bedrockToolResultBlock) string {
	var b strings.Builder
	for _, block := range result.Content {
		if block.Text != nil {
			b.WriteString(*block.Text)
		}
	}
	return b.String()
}

func bedrockRequestMedia(messages []bedrockMessage) ([]mediaDescriptor, error) {
	media := make([]mediaDescriptor, 0)
	for _, message := range messages {
		var err error
		media, err = bedrockMedia(media, message.Content)
		if err != nil {
			return nil, err
		}
	}
	return media, nil
}

func bedrockMedia(media []mediaDescriptor, blocks []bedrockContentBlock) ([]mediaDescriptor, error) {
	for _, block := range blocks {
		switch {
		case block.Image != nil:
			d, err := bedrockMediaDescriptor("image", block.Image)
			if err != nil {
				return nil, err
			}
			media = append(media, d)
		case block.Document != nil:
			d, err := bedrockMediaDescriptor("document", block.Document)
			if err != nil {
				return nil, err
			}
			media = append(media, d)
		case block.ToolResult != nil:
			var err error
			media, err = bedrockMedia(media, block.ToolResult.Content)
			if err != nil {
				return nil, err
			}
		}
	}
	return media, nil
}

func bedrockMediaDescriptor(kind string, block *bedrockMediaBlock) (mediaDescriptor, error) {
	raw, err := base64.StdEncoding.DecodeString(block.Source.Bytes)
	if err != nil {
		return mediaDescriptor{}, fmt.Errorf("%s source: malformed base64: %w", kind, err)
	}
	sum := sha256.Sum256(raw)
	return mediaDescriptor{
		Kind:      kind,
		MediaType: bedrockMediaType(kind, block.Format),
		Size:      len(raw),
		SHA256:    hex.EncodeToString(sum[:]),
	}, nil
}

func bedrockMediaType(kind, format string) string {
	format = strings.ToLower(format)
	if kind == "image" {
		switch format {
		case "png":
			return "image/png"
		case "jpeg":
			return "image/jpeg"
		case "gif":
			return "image/gif"
		case "webp":
			return "image/webp"
		default:
			return "image/" + format
		}
	}
	switch format {
	case "pdf":
		return "application/pdf"
	case "txt":
		return "text/plain"
	case "md":
		return "text/markdown"
	case "csv":
		return "text/csv"
	case "html":
		return "text/html"
	case "doc":
		return "application/msword"
	case "docx":
		return "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	case "xls":
		return "application/vnd.ms-excel"
	case "xlsx":
		return "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	default:
		return "application/octet-stream"
	}
}

func bedrockFinalRole(messages []bedrockMessage) string {
	if len(messages) == 0 {
		return ""
	}
	return messages[len(messages)-1].Role
}

func bedrockFirstTool(config *bedrockToolConfig) (string, json.RawMessage) {
	if config == nil {
		return "", nil
	}
	for _, entry := range config.Tools {
		if entry.ToolSpec != nil && entry.ToolSpec.Name != "" {
			return entry.ToolSpec.Name, bedrockToolSchema(entry.ToolSpec.InputSchema)
		}
	}
	return "", nil
}

func bedrockToolNames(config *bedrockToolConfig) []string {
	names := make([]string, 0)
	if config == nil {
		return names
	}
	for _, entry := range config.Tools {
		if entry.ToolSpec != nil && entry.ToolSpec.Name != "" {
			names = append(names, entry.ToolSpec.Name)
		}
	}
	return names
}

func bedrockToolSchema(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var wrapper struct {
		JSON json.RawMessage `json:"json"`
	}
	if json.Unmarshal(raw, &wrapper) == nil && len(wrapper.JSON) > 0 && string(wrapper.JSON) != "null" {
		return wrapper.JSON
	}
	return raw
}
