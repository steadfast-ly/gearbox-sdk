package contract

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/steadfast-ly/gearbox-sdk/gearbox"
)

var (
	pngBytes = []byte("\x89PNG\r\n\x1a\ncontract-png")
	pdfBytes = []byte("%PDF-1.7\ncontract-pdf\n")
	gifBytes = []byte("GIF89a-contract")
	bmpBytes = []byte("BM-contract")
)

func textBlock(text string) gearbox.ContentBlock {
	return gearbox.ContentBlock{Type: gearbox.ContentBlockTypeText, Text: &text}
}

func contentRequest(content ...gearbox.ContentBlock) *gearbox.CallRequest {
	return &gearbox.CallRequest{
		Model:    gearbox.Alias(modelAlias),
		Messages: []gearbox.Message{{Role: gearbox.MessageRoleUser, Content: content}},
	}
}

func mediaRequest(text string, blocks ...gearbox.ContentBlock) *gearbox.CallRequest {
	return contentRequest(append([]gearbox.ContentBlock{textBlock(text)}, blocks...)...)
}

func toolRequest(marker string, result gearbox.ContentBlock) *gearbox.CallRequest {
	name := "lookup"
	description := "Look up a value"
	input := map[string]any{}
	toolUseID := "call_1"
	tools := []gearbox.Tool{{
		Name:        name,
		Description: &description,
		InputSchema: map[string]any{"type": "object"},
	}}
	return &gearbox.CallRequest{
		Model: gearbox.Alias(modelAlias),
		Tools: &tools,
		Messages: []gearbox.Message{
			{Role: gearbox.MessageRoleUser, Content: []gearbox.ContentBlock{textBlock(marker)}},
			{
				Role: gearbox.MessageRoleAssistant,
				Content: []gearbox.ContentBlock{{
					Type:  gearbox.ContentBlockTypeToolUse,
					Id:    &toolUseID,
					Name:  &name,
					Input: &input,
				}},
			},
			{Role: gearbox.MessageRoleUser, Content: []gearbox.ContentBlock{result}},
		},
	}
}

func toolResultBlock(toolUseID string, nested ...gearbox.ContentBlock) gearbox.ContentBlock {
	return gearbox.ContentBlock{
		Type:          gearbox.ContentBlockTypeToolResult,
		ToolUseId:     &toolUseID,
		ContentBlocks: &nested,
	}
}

func expectProblem(t *testing.T, err error, status int, sentinel error, pointer string) *gearbox.Error {
	t.Helper()
	if err == nil {
		t.Fatalf("request was accepted, want %d %v", status, sentinel)
	}
	if !errors.Is(err, sentinel) {
		t.Errorf("error = %v, want %v", err, sentinel)
	}
	problem := problemOf(t, err)
	if problem.Status != status {
		t.Errorf("status = %d, want %d", problem.Status, status)
	}
	if pointer != "" && !strings.HasPrefix(problem.Detail, pointer+":") {
		t.Errorf("detail = %q, want the pointer %q", problem.Detail, pointer)
	}
	return problem
}

func assertMediaDescriptor(t *testing.T, media []stubMedia, kind, mediaType string, data []byte) {
	t.Helper()
	if len(media) != 1 {
		t.Fatalf("stub media = %+v, want one descriptor", media)
	}
	sum := sha256.Sum256(data)
	want := stubMedia{
		Kind:      kind,
		MediaType: mediaType,
		Size:      len(data),
		SHA256:    hex.EncodeToString(sum[:]),
	}
	if media[0] != want {
		t.Errorf("stub media = %+v, want %+v", media[0], want)
	}
}

func TestBase64ImageSuccess(t *testing.T) {
	client := mustClient(t, testEnv.URL, testEnv.KeySync)
	marker := uniqueMarker(t)
	req := mediaRequest(marker+" describe", gearbox.ImageBlock(gearbox.Base64Source("image/png", pngBytes)))

	result, err := client.Run(testContext(t), req)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Call.State != gearbox.CallStateSucceeded {
		t.Fatalf("state = %s, want succeeded", result.Call.State)
	}
	if got := callText(t, result.Call); got != "stub answer" {
		t.Errorf("content = %q, want the stub's answer", got)
	}
	assertMediaDescriptor(t, stubCallFor(t, marker).Media, "image", "image/png", pngBytes)
}

func TestBase64ImageAsync(t *testing.T) {
	client := mustClient(t, testEnv.URL, testEnv.KeySync)
	marker := uniqueMarker(t)
	req := mediaRequest(marker+" describe", gearbox.ImageBlock(gearbox.Base64Source("image/png", pngBytes)))
	asAsync(req)

	created, err := client.CreateCall(testContext(t), req)
	if err != nil {
		t.Fatalf("CreateCall: %v", err)
	}
	if created.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", created.StatusCode)
	}
	call, err := client.WaitCall(testContext(t), created.Call.Id.String())
	if err != nil {
		t.Fatalf("WaitCall: %v", err)
	}
	if call.State != gearbox.CallStateSucceeded {
		t.Fatalf("state = %s, want succeeded", call.State)
	}
	assertMediaDescriptor(t, stubCallFor(t, marker).Media, "image", "image/png", pngBytes)
}

func TestBase64DocumentSuccess(t *testing.T) {
	client := mustClient(t, testEnv.URL, testEnv.KeySync)
	marker := uniqueMarker(t)
	req := mediaRequest(marker+" read", gearbox.DocumentBlock(gearbox.Base64Source("application/pdf", pdfBytes)))

	result, err := client.Run(testContext(t), req)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Call.State != gearbox.CallStateSucceeded {
		t.Fatalf("state = %s, want succeeded", result.Call.State)
	}
	assertMediaDescriptor(t, stubCallFor(t, marker).Media, "document", "application/pdf", pdfBytes)
}

func TestToolResultContentBlocksTextSuccess(t *testing.T) {
	client := mustClient(t, testEnv.URL, testEnv.KeySync)
	marker := uniqueMarker(t)
	resultBlock := toolResultBlock("call_1", textBlock("tool result text"))
	req := toolRequest(marker, resultBlock)

	result, err := client.Run(testContext(t), req)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Call.State != gearbox.CallStateSucceeded {
		t.Fatalf("state = %s, want succeeded", result.Call.State)
	}
	record := stubCallFor(t, marker)
	if record.FinalRole != "tool" || record.ToolResult != "tool result text" {
		t.Errorf("stub record = %+v, want the tool result text", record)
	}
	if len(record.Media) != 0 {
		t.Errorf("stub media = %+v, want none", record.Media)
	}
}

func TestToolResultImageCapabilityUnavailable(t *testing.T) {
	client := mustClient(t, testEnv.URL, testEnv.KeySync)
	marker := uniqueMarker(t)
	resultBlock := toolResultBlock("call_1", gearbox.ImageBlock(gearbox.Base64Source("image/png", pngBytes)))
	req := toolRequest(marker, resultBlock)

	_, err := client.CreateCall(testContext(t), req)
	expectProblem(t, err, http.StatusUnprocessableEntity, gearbox.ErrCapabilityUnavailable, "")
	if got := stubCallsFor(t, marker); len(got) != 0 {
		t.Errorf("provider dispatches = %+v, want none for a refused request", got)
	}
}

func TestToolResultContentAndContentBlocksInvalid(t *testing.T) {
	client := mustClient(t, testEnv.URL, testEnv.KeySync)
	toolUseID := "call_1"
	content := "plain"
	nested := []gearbox.ContentBlock{textBlock("structured")}
	block := gearbox.ContentBlock{
		Type:          gearbox.ContentBlockTypeToolResult,
		ToolUseId:     &toolUseID,
		Content:       &content,
		ContentBlocks: &nested,
	}

	_, err := client.CreateCall(testContext(t), contentRequest(block))
	expectProblem(t, err, http.StatusBadRequest, gearbox.ErrRequestInvalid, "/messages/0/content/0")
}

func TestMediaInSystemUnsupported(t *testing.T) {
	client := mustClient(t, testEnv.URL, testEnv.KeySync)
	marker := uniqueMarker(t)
	req := textRequest(marker, marker+" hello")
	system := []gearbox.ContentBlock{gearbox.ImageBlock(gearbox.Base64Source("image/png", pngBytes))}
	req.System = &system

	_, err := client.CreateCall(testContext(t), req)
	expectProblem(t, err, http.StatusBadRequest, gearbox.ErrUnsupported, "/system/0")
}

func TestImageBMPUnsupported(t *testing.T) {
	client := mustClient(t, testEnv.URL, testEnv.KeySync)
	req := contentRequest(gearbox.ImageBlock(gearbox.Base64Source("image/bmp", bmpBytes)))

	_, err := client.CreateCall(testContext(t), req)
	expectProblem(t, err, http.StatusBadRequest, gearbox.ErrUnsupported, "/messages/0/content/0/source/media_type")
}

func TestImageGIFCapabilityUnavailable(t *testing.T) {
	client := mustClient(t, testEnv.URL, testEnv.KeySync)
	req := contentRequest(gearbox.ImageBlock(gearbox.Base64Source("image/gif", gifBytes)))

	_, err := client.CreateCall(testContext(t), req)
	expectProblem(t, err, http.StatusUnprocessableEntity, gearbox.ErrCapabilityUnavailable, "")
}

func TestUnknownMediaSourceTypeUnsupported(t *testing.T) {
	client := mustClient(t, testEnv.URL, testEnv.KeySync)
	data := base64.StdEncoding.EncodeToString(pngBytes)
	src := gearbox.MediaSource{
		Type:      gearbox.MediaSourceType("future"),
		MediaType: "image/png",
		Data:      &data,
	}
	req := contentRequest(gearbox.ImageBlock(src))

	_, err := client.CreateCall(testContext(t), req)
	expectProblem(t, err, http.StatusBadRequest, gearbox.ErrUnsupported, "/messages/0/content/0/source/type")
}

func TestS3SourceUnavailable(t *testing.T) {
	client := mustClient(t, testEnv.URL, testEnv.KeySync)
	req := contentRequest(gearbox.DocumentBlock(gearbox.S3Source("application/pdf", "s3://contract-bucket/docs/file.pdf")))

	_, err := client.CreateCall(testContext(t), req)
	expectProblem(t, err, http.StatusUnprocessableEntity, gearbox.ErrSourceUnavailable, "/messages/0/content/0/source/uri")
}
