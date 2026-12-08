package gearbox

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestListCalls(t *testing.T) {
	queries := make(chan url.Values, 1)
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/calls" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		queries <- r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"calls":[`+callJSON("succeeded")+`],"next":"cursor-2"}`)
	})

	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	state := CallStateRunning
	limit := 10
	page, err := client.ListCalls(context.Background(), ListCallsParams{
		Caller: new("caller-1"),
		From:   &from,
		Alias:  new("claude"),
		State:  &state,
		Tags:   []string{"team=search", "env=prod"},
		Cursor: new("cursor-1"),
		Limit:  &limit,
	})
	if err != nil {
		t.Fatal(err)
	}
	query := <-queries
	for key, want := range map[string]string{
		"caller": "caller-1",
		"from":   from.Format(time.RFC3339),
		"alias":  "claude",
		"state":  "running",
		"cursor": "cursor-1",
		"limit":  "10",
	} {
		if got := query.Get(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	if got := query["tag"]; !slices.Equal(got, []string{"team=search", "env=prod"}) {
		t.Errorf("tag = %v", got)
	}
	if page.Next == nil || *page.Next != "cursor-2" {
		t.Fatalf("next = %v", page.Next)
	}
	if len(page.Calls) != 1 || page.Calls[0].State != CallStateSucceeded {
		t.Fatalf("calls = %+v", page.Calls)
	}
}

func TestEachCallFollowsTheCursor(t *testing.T) {
	queries := make(chan url.Values, 2)
	var requests atomic.Int32
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		queries <- r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		if requests.Add(1) == 1 {
			_, _ = io.WriteString(w, `{"calls":[`+callJSON("succeeded")+`],"next":"p2"}`)
			return
		}
		_, _ = io.WriteString(w, `{"calls":[`+callJSON("failed")+`]}`)
	})

	var states []CallState
	err := client.EachCall(context.Background(), ListCallsParams{}, func(call Call) error {
		states = append(states, call.State)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(states, []CallState{CallStateSucceeded, CallStateFailed}) {
		t.Fatalf("states = %v", states)
	}
	if got := (<-queries).Get("cursor"); got != "" {
		t.Fatalf("first cursor = %q", got)
	}
	if got := (<-queries).Get("cursor"); got != "p2" {
		t.Fatalf("second cursor = %q", got)
	}
}

func TestEachCallStopsOnARepeatedCursor(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"calls":[],"next":"same"}`)
	})
	err := client.EachCall(context.Background(), ListCallsParams{Cursor: new("same")}, func(Call) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "repeated") {
		t.Fatalf("error = %v", err)
	}
}

func TestUsage(t *testing.T) {
	queries := make(chan url.Values, 1)
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/usage" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		queries <- r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"caller":"caller-1",
			"from":"2026-12-01T00:00:00Z",
			"to":"2026-12-02T00:00:00Z",
			"days":[{"day":"2026-12-01","calls":2,"cost":100,"input":10,"uncached":5,"cache_read":5,"cache_write_5m":0,"cache_write_1h":0,"output":3,"reasoning":1}]
		}`)
	})

	report, err := client.Usage(context.Background(), UsageParams{
		Caller: new("caller-1"),
		Tags:   []string{"team=search"},
	})
	if err != nil {
		t.Fatal(err)
	}
	query := <-queries
	if got := query.Get("caller"); got != "caller-1" {
		t.Errorf("caller = %q", got)
	}
	if got := query["tag"]; !slices.Equal(got, []string{"team=search"}) {
		t.Errorf("tag = %v", got)
	}
	if report.Caller != "caller-1" || len(report.Days) != 1 || report.Days[0].Cost != 100 {
		t.Fatalf("report = %+v", report)
	}
}

func TestSessionCalls(t *testing.T) {
	queries := make(chan url.Values, 1)
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/sessions/session-1/calls" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		queries <- r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"calls":[`+callJSON("succeeded")+`],"next":"n2"}`)
	})

	page, err := client.SessionCalls(context.Background(), "session-1", SessionCallsParams{
		Limit: new(5),
		After: new("cursor-1"),
	})
	if err != nil {
		t.Fatal(err)
	}
	query := <-queries
	if query.Get("limit") != "5" || query.Get("after") != "cursor-1" {
		t.Fatalf("query = %v", query)
	}
	if page.Next == nil || *page.Next != "n2" || len(page.Calls) != 1 {
		t.Fatalf("page = %+v", page)
	}
}

func TestAliases(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/aliases" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"models":[{"alias":"claude","capabilities":{"cache_breakpoints":true,"context_window":200000,"documents":false,"images":false,"max_output":8192,"sampling":true,"streaming":false,"thinking":true}}],
			"revision":"r1",
			"structured_output":{"dialect":"2020-12","repairs":{"default":1,"max":3,"min":0}}
		}`)
	})

	view, err := client.Aliases(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if view.Revision != "r1" || len(view.Models) != 1 {
		t.Fatalf("view = %+v", view)
	}
	if view.Models[0].Alias == nil || *view.Models[0].Alias != "claude" {
		t.Fatalf("model = %+v", view.Models[0])
	}
}

func TestRefreshCredential(t *testing.T) {
	headers := make(chan string, 1)
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/v1/credentials/anthropic" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		headers <- r.Header.Get("Gearbox-Credentials")
		w.WriteHeader(http.StatusNoContent)
	})

	if err := client.RefreshCredential(context.Background(), "anthropic", Credentials{"anthropic": APIKey("sk-ant")}); err != nil {
		t.Fatal(err)
	}
	if got := <-headers; got != `anthropic="sk-ant";type="api-key"` {
		t.Fatalf("Gearbox-Credentials = %q", got)
	}

	for name, credentials := range map[string]Credentials{
		"two members":  {"anthropic": APIKey("a"), "openai": APIKey("b")},
		"wrong member": {"openai": APIKey("b")},
		"no members":   {},
	} {
		if err := client.RefreshCredential(context.Background(), "anthropic", credentials); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
	if err := client.RefreshCredential(context.Background(), "", Credentials{"anthropic": APIKey("a")}); err == nil {
		t.Fatal("empty provider accepted")
	}
}

func TestRefreshCredentialDecodesProblem(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"type":"`+TypeURI("request_invalid")+`","title":"Invalid","status":400}`)
	})
	err := client.RefreshCredential(context.Background(), "anthropic", Credentials{"anthropic": APIKey("a")})
	if !errors.Is(err, ErrRequestInvalid) {
		t.Fatalf("error = %v", err)
	}
}
