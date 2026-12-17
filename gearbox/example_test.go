package gearbox_test

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/steadfast-ly/gearbox-sdk/gearbox"
)

const exampleCall = `{"id":"11111111-1111-4111-8111-111111111111","state":%q,"charge":0,"ambiguous":false,"flags":[],"resolved":{"chain":[],"catalog_revision":"r1","price_revision":"p1"},"attempts":[]}`

func exampleCallJSON(state string) string {
	return fmt.Sprintf(exampleCall, state)
}

func ExampleNew() {
	client, err := gearbox.New("https://gearbox.example.com", gearbox.StaticToken("api-key"))
	if err != nil {
		log.Fatal(err)
	}
	_ = client
}

func ExampleClient_CreateCall() {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, exampleCallJSON("succeeded"))
	}))
	defer server.Close()

	client, err := gearbox.New(server.URL, gearbox.StaticToken("api-key"))
	if err != nil {
		log.Fatal(err)
	}

	model := gearbox.Alias("claude")
	text := "Summarise this ticket."
	result, err := client.CreateCall(context.Background(), &gearbox.CallRequest{
		Model: model,
		Messages: []gearbox.Message{{
			Role:    gearbox.MessageRoleUser,
			Content: []gearbox.ContentBlock{{Type: gearbox.ContentBlockTypeText, Text: &text}},
		}},
	})
	if err != nil {
		log.Fatal(err)
	}

	fmt.Println(result.Call.State)
	fmt.Println(result.StatusCode)
	fmt.Println(result.IdempotencyKey != "")
	// Output:
	// succeeded
	// 200
	// true
}

func ExampleClient_WaitCall() {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		state := "running"
		if requests > 1 {
			state = "succeeded"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, exampleCallJSON(state))
	}))
	defer server.Close()

	client, err := gearbox.New(server.URL, gearbox.StaticToken("api-key"),
		gearbox.WithPollInterval(time.Millisecond, time.Millisecond))
	if err != nil {
		log.Fatal(err)
	}
	call, err := client.WaitCall(context.Background(), "11111111-1111-4111-8111-111111111111")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(call.State)
	// Output:
	// succeeded
}

func ExampleClient_CancelSession() {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		if requests == 1 {
			_, _ = io.WriteString(w, `{"cancelled":2,"calls":[],"more":true}`)
			return
		}
		_, _ = io.WriteString(w, `{"cancelled":1,"calls":[],"more":false}`)
	}))
	defer server.Close()

	client, err := gearbox.New(server.URL, gearbox.StaticToken("api-key"))
	if err != nil {
		log.Fatal(err)
	}
	result, err := client.CancelSession(context.Background(), "session-1")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(result.Cancelled, result.More)
	// Output:
	// 3 false
}

func Example_media() {
	image := gearbox.ImageBlock(gearbox.Base64Source("image/png", []byte("png")))
	document := gearbox.DocumentBlock(gearbox.S3Source("application/pdf", "s3://bucket/key"))
	request := &gearbox.CallRequest{
		Model: gearbox.Alias("claude"),
		Messages: []gearbox.Message{{
			Role:    gearbox.MessageRoleUser,
			Content: []gearbox.ContentBlock{image, document},
		}},
	}
	_ = request
	// Output:
}

func Example_constructors() {
	request := &gearbox.CallRequest{Model: gearbox.Alias("claude")}
	request.Model = gearbox.Selector("claude", gearbox.SelectorVersion("2026-01-01"), gearbox.SelectorProvider("anthropic"))
	request.Model = gearbox.Deployment("anthropic-prod")

	thinking := gearbox.ThinkingBudget(1024)
	thinking = gearbox.ThinkingEffort(gearbox.CallRequestThinkingEffortValueHigh)
	request.Thinking = &thinking

	choice := gearbox.ToolChoiceMode(gearbox.CallRequestToolChoiceModeAuto)
	choice = gearbox.ToolChoiceName("lookup")
	request.ToolChoice = &choice
	// Output:
}
