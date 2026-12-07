package contract

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

const publishedAcceptExample = "../../docs/reference/api/examples/acceptCall.json"

var placeholderToken = regexp.MustCompile(`<[^<>]+>`)

type publishedCall struct {
	ID    string `json:"id"`
	State string `json:"state"`
}

// k. The published accept example is accepted exactly as the reference
// publishes it, after only the placeholders the docs tell a reader to replace.
// The request is a raw HTTP call, not the SDK, because the example is the
// contract's own curl.
func TestPublishedAcceptExample(t *testing.T) {
	raw, err := os.ReadFile(publishedAcceptExample)
	if err != nil {
		t.Fatalf("read the published example: %v (just contract-test generates it)", err)
	}
	var example any
	if err := json.Unmarshal(raw, &example); err != nil {
		t.Fatalf("decode the published example: %v", err)
	}

	marker := uniqueMarker(t)
	replacements := map[string]string{
		"/messages/0/content/0/text": marker,
		"/model/alias":               modelAlias,
	}
	for pointer, value := range replacements {
		if err := replacePlaceholder(example, pointer, value); err != nil {
			t.Fatalf("%v; update the substitution map", err)
		}
	}
	if leftover := findPlaceholder(example, ""); leftover != "" {
		t.Fatalf("the published example still carries placeholder %s; update the substitution map", leftover)
	}

	payload, err := json.Marshal(example)
	if err != nil {
		t.Fatalf("encode the published example: %v", err)
	}
	ctx := testContext(t)
	client := &http.Client{Transport: newTransport(testEnv.CAFile), Timeout: 30 * time.Second}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, testEnv.URL+"/v1/calls", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("build the published request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer "+testEnv.KeySync)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", publishedKey(t))

	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("post the published example: %v", err)
	}
	body, readErr := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	response.Body.Close()
	if readErr != nil {
		t.Fatalf("read the published response: %v", readErr)
	}
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusAccepted {
		t.Fatalf("the published example answered %d: %s", response.StatusCode, body)
	}
	var call publishedCall
	if err := json.Unmarshal(body, &call); err != nil {
		t.Fatalf("decode the published response: %v", err)
	}
	if call.ID == "" {
		t.Fatalf("the published response has no Call id: %s", body)
	}

	call = waitPublishedCall(t, ctx, client, call)
	if call.State != "succeeded" {
		t.Fatalf("the published example's Call ended %s, want succeeded", call.State)
	}
}

func waitPublishedCall(t *testing.T, ctx context.Context, client *http.Client, call publishedCall) publishedCall {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for call.State != "succeeded" {
		if call.State == "failed" || call.State == "cancelled" {
			t.Fatalf("the published example's Call ended %s", call.State)
		}
		if time.Now().After(deadline) {
			t.Fatalf("the published example's Call did not succeed within 30s (state %s)", call.State)
		}
		time.Sleep(100 * time.Millisecond)
		request, err := http.NewRequestWithContext(ctx, http.MethodGet,
			testEnv.URL+"/v1/calls/"+url.PathEscape(call.ID), nil)
		if err != nil {
			t.Fatalf("build the poll request: %v", err)
		}
		request.Header.Set("Authorization", "Bearer "+testEnv.KeySync)
		response, err := client.Do(request)
		if err != nil {
			t.Fatalf("poll the published Call: %v", err)
		}
		body, readErr := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		response.Body.Close()
		if readErr != nil {
			t.Fatalf("read the poll response: %v", readErr)
		}
		if response.StatusCode != http.StatusOK {
			t.Fatalf("polling the published Call answered %d: %s", response.StatusCode, body)
		}
		if err := json.Unmarshal(body, &call); err != nil {
			t.Fatalf("decode the polled Call: %v", err)
		}
	}
	return call
}

// replacePlaceholder writes value at an RFC 6901 pointer, but only where the
// example still carries a placeholder. A moved field or a changed placeholder
// is a failed substitution, never a silent no-op.
func replacePlaceholder(root any, pointer, value string) error {
	parts := strings.Split(strings.TrimPrefix(pointer, "/"), "/")
	current := root
	for i, part := range parts {
		last := i == len(parts)-1
		switch node := current.(type) {
		case map[string]any:
			existing, ok := node[part]
			if !ok {
				return fmt.Errorf("the published example has no value at %s", pointer)
			}
			if last {
				return writePlaceholder(node, part, existing, value, pointer)
			}
			current = existing
		case []any:
			index, err := strconv.Atoi(part)
			if err != nil || index < 0 || index >= len(node) {
				return fmt.Errorf("the published example has no value at %s", pointer)
			}
			if last {
				existing := node[index]
				text, ok := existing.(string)
				if !ok || !placeholderToken.MatchString(text) {
					return fmt.Errorf("%s is %#v, not a placeholder", pointer, existing)
				}
				node[index] = value
				return nil
			}
			current = node[index]
		default:
			return fmt.Errorf("the published example has no value at %s", pointer)
		}
	}
	return fmt.Errorf("the published example has no value at %s", pointer)
}

func writePlaceholder(node map[string]any, key string, existing any, value, pointer string) error {
	text, ok := existing.(string)
	if !ok || !placeholderToken.MatchString(text) {
		return fmt.Errorf("%s is %#v, not a placeholder", pointer, existing)
	}
	node[key] = value
	return nil
}

// findPlaceholder reports the first angle-bracket token left in the body, with
// its pointer, so a new required field cannot be silently dropped.
func findPlaceholder(root any, pointer string) string {
	switch node := root.(type) {
	case map[string]any:
		for key, value := range node {
			if found := findPlaceholder(value, pointer+"/"+key); found != "" {
				return found
			}
		}
	case []any:
		for index, value := range node {
			if found := findPlaceholder(value, fmt.Sprintf("%s/%d", pointer, index)); found != "" {
				return found
			}
		}
	case string:
		if token := placeholderToken.FindString(node); token != "" {
			return fmt.Sprintf("%q at %s", token, pointer)
		}
	}
	return ""
}

func publishedKey(t *testing.T) string {
	t.Helper()
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatalf("generate the published request's key: %v", err)
	}
	return hex.EncodeToString(b[:])
}
