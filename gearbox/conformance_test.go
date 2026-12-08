package gearbox_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/google/uuid"

	"github.com/steadfast-ly/gearbox-sdk/gearbox"
)

// The contract test validates what CreateCall would send against the vendored
// document. kin-openapi is the parser oapi-codegen itself uses, so the test and
// the generator agree on the dialect; a request the SDK can build but the
// contract refuses is caught here rather than against a live server.
func TestCallRequestConformsToTheContract(t *testing.T) {
	doc := loadContract(t)

	t.Run("every request field", func(t *testing.T) {
		body, err := json.Marshal(fullRequest())
		if err != nil {
			t.Fatal(err)
		}
		if err := validateCallBody(doc, body); err != nil {
			t.Fatalf("request does not conform: %v", err)
		}
	})

	t.Run("each model ref", func(t *testing.T) {
		alias := gearbox.Alias("claude")
		selector := gearbox.Selector("claude")
		deployment := gearbox.Deployment("anthropic-prod")
		for name, model := range map[string]gearbox.ModelRef{
			"alias":      alias,
			"selector":   selector,
			"deployment": deployment,
		} {
			t.Run(name, func(t *testing.T) {
				body, err := json.Marshal(minimalRequestWithModel(model))
				if err != nil {
					t.Fatal(err)
				}
				if err := validateCallBody(doc, body); err != nil {
					t.Fatalf("request does not conform: %v", err)
				}
			})
		}
	})

	t.Run("async delivery", func(t *testing.T) {
		request := minimalRequestWithModel(aliasModel())
		delivery := gearbox.CallRequestDeliveryAsync
		request.Delivery = &delivery
		body, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		if err := validateCallBody(doc, body); err != nil {
			t.Fatalf("request does not conform: %v", err)
		}
	})

	t.Run("unknown member is refused", func(t *testing.T) {
		body := []byte(`{"model":{"alias":"claude"},"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}],"unknown":true}`)
		if err := validateCallBody(doc, body); err == nil {
			t.Fatal("the validator accepted an unknown member, so it is not validating")
		}
	})
}

func loadContract(t *testing.T) *openapi3.T {
	t.Helper()
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromFile("../api/openapi.yaml")
	if err != nil {
		t.Fatalf("load the vendored contract: %v", err)
	}
	if err := doc.Validate(loader.Context); err != nil {
		t.Fatalf("the vendored contract is invalid: %v", err)
	}
	return doc
}

func validateCallBody(doc *openapi3.T, body []byte) error {
	pathItem := doc.Paths.Find("/v1/calls")
	if pathItem == nil || pathItem.Post == nil {
		return &routeError{"the contract has no POST /v1/calls"}
	}
	route := &routers.Route{
		Spec:      doc,
		Server:    &openapi3.Server{URL: "https://gearbox"},
		Path:      "/v1/calls",
		PathItem:  pathItem,
		Method:    http.MethodPost,
		Operation: pathItem.Post,
	}
	request := httptest.NewRequest(http.MethodPost, "https://gearbox/v1/calls", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer token")
	request.Header.Set("Idempotency-Key", "test-key")
	request.Header.Set("Gearbox-Credentials", `anthropic="sk-ant";type="api-key"`)

	return openapi3filter.ValidateRequest(context.Background(), &openapi3filter.RequestValidationInput{
		Request:    request,
		PathParams: map[string]string{},
		Route:      route,
		Options: &openapi3filter.Options{
			AuthenticationFunc: openapi3filter.NoopAuthenticationFunc,
		},
	})
}

type routeError struct{ message string }

func (e *routeError) Error() string { return e.message }

func aliasModel() gearbox.ModelRef {
	return gearbox.Alias("claude")
}

func minimalRequestWithModel(model gearbox.ModelRef) *gearbox.CallRequest {
	text := "hello"
	return &gearbox.CallRequest{
		Model: model,
		Messages: []gearbox.Message{{
			Role:    gearbox.MessageRoleUser,
			Content: []gearbox.ContentBlock{{Type: gearbox.ContentBlockTypeText, Text: &text}},
		}},
	}
}

func fullRequest() *gearbox.CallRequest {
	model := gearbox.Selector("claude", gearbox.SelectorVersion("2026-01-01"), gearbox.SelectorProvider("anthropic"))
	thinking := gearbox.ThinkingBudget(1024)
	toolChoice := gearbox.ToolChoiceName("lookup")
	parent := uuid.MustParse("22222222-2222-4222-8222-222222222222")
	system := "be brief"
	request := minimalRequestWithModel(model)
	request.System = &[]gearbox.ContentBlock{{Type: gearbox.ContentBlockTypeText, Text: &system}}
	request.Tools = &[]gearbox.Tool{{
		Name:        "lookup",
		Description: new("look something up"),
		InputSchema: map[string]any{"type": "object"},
		Strict:      new(true),
	}}
	request.ToolChoice = &toolChoice
	request.OutputSchema = &map[string]any{
		"type":       "object",
		"properties": map[string]any{"answer": map[string]any{"type": "string"}},
	}
	request.Repairs = new(2)
	request.MaxTokens = new(1024)
	request.Temperature = new(float32(0.2))
	request.TopP = new(float32(0.9))
	request.Stop = &[]string{"END"}
	request.Thinking = &thinking
	request.Delivery = new(gearbox.CallRequestDeliverySync)
	request.WaitSeconds = new(10)
	request.DeadlineSeconds = new(60)
	request.MaxCost = new(5000)
	request.OnAmbiguous = new(gearbox.CallRequestOnAmbiguousRetryOnce)
	request.OnDegraded = new(gearbox.CallRequestOnDegradedAllow)
	request.AllowContextPromotion = new(true)
	request.Session = new("session-1")
	request.Parent = &parent
	request.Principal = new("user-1")
	request.Tags = &map[string]string{"team": "search"}
	return request
}

func ptr[T any](value T) *T { return &value }
