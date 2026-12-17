package gearbox_test

import (
	"encoding/json"
	"testing"

	"github.com/steadfast-ly/gearbox-sdk/gearbox"
)

func TestMediaConstructorsJSON(t *testing.T) {
	version := "v1"
	s3Versioned := gearbox.S3Source("application/pdf", "s3://bucket/key")
	s3Versioned.VersionId = &version

	tests := []struct {
		name  string
		value any
		want  string
	}{
		{"base64 source", gearbox.Base64Source("image/png", []byte{0xfb, 0xff, 0xfe, 0x01}), `{"data":"+//+AQ==","media_type":"image/png","type":"base64"}`},
		{"s3 source", gearbox.S3Source("application/pdf", "s3://bucket/key"), `{"media_type":"application/pdf","type":"s3","uri":"s3://bucket/key"}`},
		{"s3 source with version", s3Versioned, `{"media_type":"application/pdf","type":"s3","uri":"s3://bucket/key","version_id":"v1"}`},
		{"image block", gearbox.ImageBlock(gearbox.Base64Source("image/png", []byte{0xfb, 0xff, 0xfe, 0x01})), `{"source":{"data":"+//+AQ==","media_type":"image/png","type":"base64"},"type":"image"}`},
		{"document block", gearbox.DocumentBlock(gearbox.S3Source("application/pdf", "s3://bucket/key")), `{"source":{"media_type":"application/pdf","type":"s3","uri":"s3://bucket/key"},"type":"document"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := json.Marshal(tt.value)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tt.want {
				t.Fatalf("JSON = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestToolResultContentBlocksJSON(t *testing.T) {
	toolUseID := "toolu_1"
	text := "done"
	content := []gearbox.ContentBlock{
		{Type: gearbox.ContentBlockTypeText, Text: &text},
		gearbox.ImageBlock(gearbox.Base64Source("image/png", []byte("png"))),
		gearbox.DocumentBlock(gearbox.S3Source("application/pdf", "s3://bucket/key")),
	}
	message := gearbox.Message{
		Role: gearbox.MessageRoleUser,
		Content: []gearbox.ContentBlock{{
			Type:          gearbox.ContentBlockTypeToolResult,
			ToolUseId:     &toolUseID,
			ContentBlocks: &content,
		}},
	}
	got, err := json.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"content":[{"content_blocks":[{"text":"done","type":"text"},{"source":{"data":"cG5n","media_type":"image/png","type":"base64"},"type":"image"},{"source":{"media_type":"application/pdf","type":"s3","uri":"s3://bucket/key"},"type":"document"}],"tool_use_id":"toolu_1","type":"tool_result"}],"role":"user"}`
	if string(got) != want {
		t.Fatalf("JSON = %s, want %s", got, want)
	}
}

func TestUnknownMediaSourceTypeRoundTrip(t *testing.T) {
	src := gearbox.MediaSource{Type: gearbox.MediaSourceType("future"), MediaType: "image/png"}
	data, err := json.Marshal(src)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `{"media_type":"image/png","type":"future"}` {
		t.Fatalf("JSON = %s", data)
	}
	var decoded gearbox.MediaSource
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Type != gearbox.MediaSourceType("future") || decoded.MediaType != "image/png" {
		t.Fatalf("decoded = %+v", decoded)
	}
	if decoded.Type.Known() {
		t.Fatal("unknown type reports Known")
	}
}
