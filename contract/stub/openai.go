package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	openaiStubText     = "stub answer"
	openaiInputTokens  = 10
	openaiOutputTokens = 5
	openaiErrorType    = "server_error"
)

var openaiTextChunks = []string{"stub ", "answer"}

type openaiChunk struct {
	ID      string              `json:"id"`
	Object  string              `json:"object"`
	Created int64               `json:"created"`
	Model   string              `json:"model"`
	Choices []openaiChunkChoice `json:"choices"`
	Usage   *usage              `json:"usage,omitempty"`
}

type openaiChunkChoice struct {
	Index        int              `json:"index"`
	Delta        openaiChunkDelta `json:"delta"`
	FinishReason *string          `json:"finish_reason"`
}

type openaiChunkDelta struct {
	Role      string                `json:"role,omitempty"`
	Content   *string               `json:"content,omitempty"`
	ToolCalls []openaiChunkToolCall `json:"tool_calls,omitempty"`
}

type openaiChunkToolCall struct {
	Index    int                     `json:"index"`
	ID       string                  `json:"id,omitempty"`
	Type     string                  `json:"type,omitempty"`
	Function openaiChunkFunctionCall `json:"function"`
}

type openaiChunkFunctionCall struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments"`
}

type openaiSSEWriter struct {
	w http.ResponseWriter
	f http.Flusher
}

func newOpenAISSEWriter(w http.ResponseWriter) *openaiSSEWriter {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	f, _ := w.(http.Flusher)
	return &openaiSSEWriter{w: w, f: f}
}

func (s *openaiSSEWriter) data(payload any) error {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(s.w, "data: %s\n\n", encoded); err != nil {
		return err
	}
	if s.f != nil {
		s.f.Flush()
	}
	return nil
}

func (s *openaiSSEWriter) done() error {
	if _, err := io.WriteString(s.w, "data: [DONE]\n\n"); err != nil {
		return err
	}
	if s.f != nil {
		s.f.Flush()
	}
	return nil
}

func (s *openaiSSEWriter) comment(text string) error {
	if _, err := fmt.Fprintf(s.w, ": %s\n\n", text); err != nil {
		return err
	}
	if s.f != nil {
		s.f.Flush()
	}
	return nil
}

func (s *openaiSSEWriter) silence(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	deadline := time.Now().Add(d)
	for {
		if err := s.comment("ping"); err != nil {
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

func openaiErrorChunk(message string) map[string]any {
	return map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    openaiErrorType,
			"param":   nil,
			"code":    nil,
		},
	}
}

type openaiStreamPlan struct {
	model        string
	index        int
	created      int64
	reply        string
	content      string
	toolCall     *toolCall
	includeUsage bool
	markers      streamMarkers
	hold         bool
	faultError   bool
	faultCut     bool
	holdText     string
}

func (s *server) handleChatStream(w http.ResponseWriter, r *http.Request, req chatRequest) {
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

	markerText := ""
	if last.role == "user" {
		markerText = last.text
	}
	markers := parseStreamMarkers(markerText)

	reply := "text"
	content := openaiStubText
	errMessage := ""
	var delay time.Duration
	switch {
	case mismatch != nil:
		reply, errMessage = "error", mismatch.Error()
	case mediaErr != nil:
		reply, errMessage = "error", mediaErr.Error()
	case last.role == "user" && strings.Contains(last.text, "FAIL"):
		reply, errMessage = "error", "the stub's FAIL marker"
	case last.role == "user" && strings.Contains(last.text, "SLOW"):
		delay = s.slowDelay
	case last.role == "user" && strings.Contains(last.text, "TOOL") && toolName != "":
		reply = "tool_call"
	case last.role == "user" && strings.Contains(last.text, "LENGTH"):
		reply = "length"
	case formatType == "json_schema" && req.ResponseFormat.JSONSchema != nil:
		reply = "json"
		if encoded, err := json.Marshal(example(req.ResponseFormat.JSONSchema.Schema)); err == nil {
			content = string(encoded)
		} else {
			content = "null"
		}
	}

	hold, faultError, faultCut := false, false, false
	if reply != "error" {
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

	recorded := newRecord(r, "/v1/chat/completions", true)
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
	recorded.DelayMS = int((delay + markers.Pause) / time.Millisecond)
	recorded.Reply = reply
	recorded.CreatedAt = s.now().UTC().Format(time.RFC3339Nano)
	index := s.append(recorded)

	var call *toolCall
	if reply == "tool_call" {
		built := toolCallFor(index, toolName, toolSchema)
		call = &built
		s.setIssued(index, []string{built.ID})
	}
	if reply == "error" {
		writeOpenAIError(w, http.StatusBadRequest, errMessage)
		return
	}
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
	}
	s.streamChat(w, r, openaiStreamPlan{
		model:        req.Model,
		index:        index,
		created:      s.now().Unix(),
		reply:        reply,
		content:      content,
		toolCall:     call,
		includeUsage: req.StreamOptions != nil && req.StreamOptions.IncludeUsage,
		markers:      markers,
		hold:         hold,
		faultError:   faultError,
		faultCut:     faultCut,
		holdText:     lastUser.text,
	})
}

func (s *server) streamChat(w http.ResponseWriter, r *http.Request, plan openaiStreamPlan) {
	ctx := r.Context()
	sw := newOpenAISSEWriter(w)
	if err := sw.silence(ctx, plan.markers.Silence); err != nil {
		return
	}
	base := openaiChunk{
		ID:      fmt.Sprintf("chatcmpl-stub-%d", plan.index),
		Object:  "chat.completion.chunk",
		Created: plan.created,
		Model:   plan.model,
	}
	role := base
	role.Choices = []openaiChunkChoice{{Index: 0, Delta: openaiChunkDelta{Role: "assistant"}}}
	if sw.data(role) != nil {
		return
	}

	deltas, finishReason := openaiStreamDeltas(plan)
	if sw.data(openaiChunkWith(base, deltas[0])) != nil {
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
		_ = sw.data(openaiErrorChunk("the stub's STREAM_ERROR marker"))
		return
	}
	if plan.faultCut {
		return
	}
	for _, delta := range deltas[1:] {
		if sw.data(openaiChunkWith(base, delta)) != nil {
			return
		}
	}
	finish := finishReason
	if sw.data(openaiChunkWith(base, openaiChunkChoice{
		Index: 0, FinishReason: &finish,
	})) != nil {
		return
	}
	if plan.includeUsage {
		usageChunk := base
		usageChunk.Choices = []openaiChunkChoice{}
		usageChunk.Usage = &usage{
			PromptTokens:     openaiInputTokens,
			CompletionTokens: openaiOutputTokens,
			TotalTokens:      openaiInputTokens + openaiOutputTokens,
		}
		if sw.data(usageChunk) != nil {
			return
		}
	}
	_ = sw.done()
}

func openaiChunkWith(base openaiChunk, choice openaiChunkChoice) openaiChunk {
	base.Choices = []openaiChunkChoice{choice}
	return base
}

func openaiStreamDeltas(plan openaiStreamPlan) ([]openaiChunkChoice, string) {
	if plan.reply == "tool_call" && plan.toolCall != nil {
		fragments := splitFragments(plan.toolCall.Function.Arguments)
		deltas := make([]openaiChunkChoice, 0, len(fragments))
		for i, fragment := range fragments {
			tc := openaiChunkToolCall{
				Index:    0,
				Function: openaiChunkFunctionCall{Arguments: fragment},
			}
			if i == 0 {
				tc.ID = plan.toolCall.ID
				tc.Type = plan.toolCall.Type
				tc.Function.Name = plan.toolCall.Function.Name
			}
			deltas = append(deltas, openaiChunkChoice{
				Index: 0,
				Delta: openaiChunkDelta{ToolCalls: []openaiChunkToolCall{tc}},
			})
		}
		return deltas, "tool_calls"
	}
	finish := "stop"
	chunks := openaiTextChunks
	switch plan.reply {
	case "json":
		chunks = []string{plan.content}
	case "length":
		finish = "length"
	}
	deltas := make([]openaiChunkChoice, 0, len(chunks))
	for _, text := range chunks {
		content := text
		deltas = append(deltas, openaiChunkChoice{
			Index: 0,
			Delta: openaiChunkDelta{Content: &content},
		})
	}
	return deltas, finish
}

func toolCallFor(index int, toolName string, toolSchema json.RawMessage) toolCall {
	args := "{}"
	if len(toolSchema) > 0 {
		if encoded, err := json.Marshal(example(toolSchema)); err == nil {
			args = string(encoded)
		}
	}
	return toolCall{
		ID:       fmt.Sprintf("call_stub_%d", index),
		Type:     "function",
		Function: functionCall{Name: toolName, Arguments: args},
	}
}
