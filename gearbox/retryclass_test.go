package gearbox

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/steadfast-ly/gearbox-sdk/internal/retry"
)

// The docs' Clients retry column is this table. The Go client must classify
// every entry the same way: a retryable status, and a response it is willing to
// repeat.
func TestRetryClassificationMatchesTheTable(t *testing.T) {
	client := &Client{maxResponseBytes: 1 << 20}
	entries := retry.Entries()
	if len(entries) == 0 {
		t.Fatal("the retry table is empty")
	}
	for name, entry := range entries {
		body, err := json.Marshal(map[string]any{
			"type":   TypeURI(name),
			"title":  name,
			"status": entry.Status,
		})
		if err != nil {
			t.Fatal(err)
		}
		resp := &http.Response{
			StatusCode: entry.Status,
			Header:     http.Header{"Content-Type": []string{"application/problem+json"}},
			Body:       io.NopCloser(bytes.NewReader(body)),
		}
		got := retryableStatus(entry.Status)
		if got {
			ok, err := client.retryableResponse(resp)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			got = ok
		}
		if got != entry.Automatic {
			t.Errorf("%s: client retries = %v, table says %v", name, got, entry.Automatic)
		}
	}
}

// A failed sync wait is a 503 the client returns rather than retries: the
// problem names the accepted Call, so the caller polls it.
func TestFailedSyncWaitIsNotRetried(t *testing.T) {
	client := &Client{maxResponseBytes: 1 << 20}
	body, err := json.Marshal(map[string]any{
		"type":    TypeURI("unavailable"),
		"title":   "Unavailable",
		"status":  503,
		"call_id": "11111111-1111-4111-8111-111111111111",
	})
	if err != nil {
		t.Fatal(err)
	}
	resp := &http.Response{
		StatusCode: 503,
		Header:     http.Header{"Content-Type": []string{"application/problem+json"}},
		Body:       io.NopCloser(bytes.NewReader(body)),
	}
	ok, err := client.retryableResponse(resp)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("a failed sync wait must be returned, not retried")
	}
}
