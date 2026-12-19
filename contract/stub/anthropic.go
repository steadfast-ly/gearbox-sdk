package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	anthropicStubText     = "stub answer"
	anthropicInputTokens  = 10
	anthropicOutputTokens = 5
)

var anthropicTextChunks = []string{"stub ", "answer"}

const (
	anthropicEventMessageStart      = "message_start"
	anthropicEventContentBlockStart = "content_block_start"
	anthropicEventContentBlockDelta = "content_block_delta"
	anthropicEventContentBlockStop  = "content_block_stop"
	anthropicEventMessageDelta      = "message_delta"
	anthropicEventMessageStop       = "message_stop"
	anthropicEventError             = "error"
)

type anthropicMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type anthropicBlock struct {
	Type      string           `json:"type"`
	Text      string           `json:"text"`
	ID        string           `json:"id"`
	ToolUseID string           `json:"tool_use_id"`
	Content   json.RawMessage  `json:"content"`
	Source    *anthropicSource `json:"source"`
}

type anthropicSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

type anthropicTool struct {
	Name        string          `json:"name"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type anthropicRequest struct {
	Model    string             `json:"model"`
	Stream   bool               `json:"stream"`
	Messages []anthropicMessage `json:"messages"`
	Tools    []anthropicTool    `json:"tools"`
}

func (s *server) handleMessages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBytes+1))
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "read request")
		return
	}
	if len(body) > maxRequestBytes {
		writeAnthropicError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request too large")
		return
	}
	var req anthropicRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "invalid JSON body")
		return
	}

	lastUser := anthropicLastUserText(req.Messages)
	markers := parseStreamMarkers(anthropicFinalText(req.Messages))
	assistantIDs, toolCallID, toolResult := anthropicToolTurn(req.Messages)
	media, err := anthropicRequestMedia(req.Messages)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	toolName, toolSchema := anthropicFirstTool(req.Tools)
	toolCall := markers.Tool && toolName != ""
	reply := "text"
	if toolCall {
		reply = "tool_call"
	}

	hold, faultError, faultCut := false, false, false
	if req.Stream {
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

	recorded := record{
		Route:                "/v1/messages",
		Stream:               req.Stream,
		AuthorizationSHA256:  sha256Hex(r.Header.Get("Authorization")),
		APIKeySHA256:         apiKeyDigest(r.Header.Get("X-Api-Key")),
		Model:                req.Model,
		LastUserText:         lastUser,
		FinalRole:            anthropicFinalRole(req.Messages),
		ToolNames:            anthropicToolNames(req.Tools),
		AssistantToolCallIDs: assistantIDs,
		ToolCallID:           toolCallID,
		ToolResult:           toolResult,
		Media:                media,
		Hold:                 hold,
		DelayMS:              int(markers.Pause / time.Millisecond),
		Reply:                reply,
		CreatedAt:            s.now().UTC().Format(time.RFC3339Nano),
	}
	index := s.append(recorded)
	toolID := fmt.Sprintf("toolu_stub_%d", index)
	if toolCall {
		s.setIssued(index, []string{toolID})
	}

	if !req.Stream {
		writeAnthropicMessage(w, req.Model, index, toolCall, toolID, toolName, toolSchema)
		return
	}
	s.streamAnthropic(w, r, anthropicStreamPlan{
		model:      req.Model,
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

type anthropicStreamPlan struct {
	model      string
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

func (s *server) streamAnthropic(w http.ResponseWriter, r *http.Request, plan anthropicStreamPlan) {
	ctx := r.Context()
	sw := newSSEWriter(w)
	if err := sw.silence(ctx, plan.markers.Silence); err != nil {
		return
	}

	msgID := fmt.Sprintf("msg_stub_%d", plan.index)
	if sw.event(anthropicEventMessageStart, map[string]any{
		"type": anthropicEventMessageStart,
		"message": map[string]any{
			"id": msgID, "type": "message", "role": "assistant", "model": plan.model,
			"content": []any{},
			"usage":   map[string]any{"input_tokens": anthropicInputTokens, "output_tokens": 1},
		},
	}) != nil {
		return
	}

	stopReason := "end_turn"
	var deltas []map[string]any
	if plan.toolCall {
		stopReason = "tool_use"
		if sw.event(anthropicEventContentBlockStart, map[string]any{
			"type": anthropicEventContentBlockStart, "index": 0,
			"content_block": map[string]any{
				"type": "tool_use", "id": plan.toolID, "name": plan.toolName, "input": map[string]any{},
			},
		}) != nil {
			return
		}
		for _, fragment := range splitFragments(string(anthropicToolInput(plan.toolSchema))) {
			deltas = append(deltas, map[string]any{"type": "input_json_delta", "partial_json": fragment})
		}
	} else {
		if sw.event(anthropicEventContentBlockStart, map[string]any{
			"type": anthropicEventContentBlockStart, "index": 0,
			"content_block": map[string]any{"type": "text", "text": ""},
		}) != nil {
			return
		}
		for _, chunk := range anthropicTextChunks {
			deltas = append(deltas, map[string]any{"type": "text_delta", "text": chunk})
		}
	}

	if sw.event(anthropicEventContentBlockDelta, map[string]any{
		"type": anthropicEventContentBlockDelta, "index": 0, "delta": deltas[0],
	}) != nil {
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
		_ = sw.event(anthropicEventError, map[string]any{
			"type":  anthropicEventError,
			"error": map[string]any{"type": "overloaded_error", "message": "the stub's STREAM_ERROR marker"},
		})
		return
	}
	if plan.faultCut {
		return
	}

	for _, delta := range deltas[1:] {
		if sw.event(anthropicEventContentBlockDelta, map[string]any{
			"type": anthropicEventContentBlockDelta, "index": 0, "delta": delta,
		}) != nil {
			return
		}
	}
	if sw.event(anthropicEventContentBlockStop, map[string]any{
		"type": anthropicEventContentBlockStop, "index": 0,
	}) != nil {
		return
	}
	if sw.event(anthropicEventMessageDelta, map[string]any{
		"type":  anthropicEventMessageDelta,
		"delta": map[string]any{"stop_reason": stopReason, "stop_sequence": nil},
		"usage": map[string]any{"input_tokens": anthropicInputTokens, "output_tokens": anthropicOutputTokens},
	}) != nil {
		return
	}
	_ = sw.event(anthropicEventMessageStop, map[string]any{"type": anthropicEventMessageStop})
}

func writeAnthropicMessage(w http.ResponseWriter, model string, index int, toolCall bool, toolID, toolName string, toolSchema json.RawMessage) {
	content := []any{map[string]any{"type": "text", "text": anthropicStubText}}
	stopReason := "end_turn"
	if toolCall {
		content = []any{map[string]any{
			"type": "tool_use", "id": toolID, "name": toolName, "input": anthropicToolInput(toolSchema),
		}}
		stopReason = "tool_use"
	}
	writeAnthropicJSON(w, http.StatusOK, map[string]any{
		"id": fmt.Sprintf("msg_stub_%d", index), "type": "message", "role": "assistant", "model": model,
		"content": content, "stop_reason": stopReason, "stop_sequence": nil,
		"usage": map[string]any{"input_tokens": anthropicInputTokens, "output_tokens": anthropicOutputTokens},
	})
}

func writeAnthropicError(w http.ResponseWriter, status int, errType, message string) {
	writeAnthropicJSON(w, status, map[string]any{
		"type":  anthropicEventError,
		"error": map[string]any{"type": errType, "message": message},
	})
}

func writeAnthropicJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func anthropicToolInput(schema json.RawMessage) json.RawMessage {
	if len(schema) == 0 {
		return json.RawMessage(`{}`)
	}
	encoded, err := json.Marshal(example(schema))
	if err != nil || len(encoded) == 0 || string(encoded) == "null" {
		return json.RawMessage(`{}`)
	}
	return encoded
}

func anthropicBlocks(raw json.RawMessage) []anthropicBlock {
	if len(raw) == 0 {
		return nil
	}
	var blocks []anthropicBlock
	if json.Unmarshal(raw, &blocks) != nil {
		return nil
	}
	return blocks
}

func anthropicMessageText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var b strings.Builder
	for _, block := range anthropicBlocks(raw) {
		if block.Type == "text" {
			b.WriteString(block.Text)
		}
	}
	return b.String()
}

// anthropicFinalText returns the text of the final message when it is a user
// message, so a tool_result-only turn carries no markers.
func anthropicFinalText(messages []anthropicMessage) string {
	if len(messages) == 0 {
		return ""
	}
	last := messages[len(messages)-1]
	if last.Role != "user" {
		return ""
	}
	return anthropicMessageText(last.Content)
}

// anthropicLastUserText returns the last user message carrying text, so
// last_user_text survives a tool round trip's tool_result-only user message.
func anthropicLastUserText(messages []anthropicMessage) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != "user" {
			continue
		}
		if text := anthropicMessageText(messages[i].Content); text != "" {
			return text
		}
	}
	return ""
}

// anthropicToolTurn reports the tool_use ids of the assistant turn before the
// final message, and the final tool_result's id and text content.
func anthropicToolTurn(messages []anthropicMessage) ([]string, string, string) {
	if len(messages) == 0 || messages[len(messages)-1].Role != "user" {
		return nil, "", ""
	}
	blocks := anthropicBlocks(messages[len(messages)-1].Content)
	var result *anthropicBlock
	for i := range blocks {
		if blocks[i].Type == "tool_result" {
			result = &blocks[i]
		}
	}
	if result == nil {
		return nil, "", ""
	}
	var ids []string
	if len(messages) >= 2 && messages[len(messages)-2].Role == "assistant" {
		for _, block := range anthropicBlocks(messages[len(messages)-2].Content) {
			if block.Type == "tool_use" && block.ID != "" {
				ids = append(ids, block.ID)
			}
		}
	}
	return ids, result.ToolUseID, anthropicMessageText(result.Content)
}

func anthropicRequestMedia(messages []anthropicMessage) ([]mediaDescriptor, error) {
	media := make([]mediaDescriptor, 0)
	for _, message := range messages {
		var err error
		media, err = anthropicMedia(media, anthropicBlocks(message.Content))
		if err != nil {
			return nil, err
		}
	}
	return media, nil
}

func anthropicMedia(media []mediaDescriptor, blocks []anthropicBlock) ([]mediaDescriptor, error) {
	for _, block := range blocks {
		switch block.Type {
		case "image", "document":
			if block.Source == nil || block.Source.Type != "base64" {
				continue
			}
			raw, err := base64.StdEncoding.DecodeString(block.Source.Data)
			if err != nil {
				return nil, fmt.Errorf("%s source: malformed base64: %w", block.Type, err)
			}
			sum := sha256.Sum256(raw)
			media = append(media, mediaDescriptor{
				Kind:      block.Type,
				MediaType: block.Source.MediaType,
				Size:      len(raw),
				SHA256:    hex.EncodeToString(sum[:]),
			})
		case "tool_result":
			var err error
			media, err = anthropicMedia(media, anthropicBlocks(block.Content))
			if err != nil {
				return nil, err
			}
		}
	}
	return media, nil
}

func anthropicFinalRole(messages []anthropicMessage) string {
	if len(messages) == 0 {
		return ""
	}
	return messages[len(messages)-1].Role
}

func anthropicFirstTool(tools []anthropicTool) (string, json.RawMessage) {
	for _, tool := range tools {
		if tool.Name != "" {
			return tool.Name, tool.InputSchema
		}
	}
	return "", nil
}

func anthropicToolNames(tools []anthropicTool) []string {
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		if tool.Name != "" {
			names = append(names, tool.Name)
		}
	}
	return names
}
