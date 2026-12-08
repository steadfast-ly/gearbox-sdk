package gearbox

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// ListCallsParams filters and pages GET /v1/calls.
type ListCallsParams struct {
	Caller   *string
	From     *time.Time
	To       *time.Time
	Alias    *string
	Family   *string
	Version  *string
	Provider *string
	State    *CallState
	Tags     []string
	Cursor   *string
	Limit    *int
}

// ListCalls returns one page of the Caller's Calls, newest first. Follow
// CallList.Next with EachCall, or pass it as Cursor.
func (c *Client) ListCalls(ctx context.Context, params ListCallsParams) (*CallList, error) {
	query := url.Values{}
	addString(query, "caller", params.Caller)
	addTime(query, "from", params.From)
	addTime(query, "to", params.To)
	addString(query, "alias", params.Alias)
	addString(query, "family", params.Family)
	addString(query, "version", params.Version)
	addString(query, "provider", params.Provider)
	if params.State != nil {
		query.Set("state", string(*params.State))
	}
	for _, tag := range params.Tags {
		query.Add("tag", tag)
	}
	addString(query, "cursor", params.Cursor)
	addInt(query, "limit", params.Limit)

	resp, err := c.do(ctx, request{
		method: http.MethodGet,
		url:    withQuery(c.endpoint("v1", "calls"), query),
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeProblem(resp)
	}
	var page CallList
	if err := c.decodeJSON(resp.Body, &page); err != nil {
		return nil, err
	}
	return &page, nil
}

// EachCall follows the cursor and calls fn for every Call. It stops on fn's
// error, on a repeated cursor, or when the page has no next cursor.
func (c *Client) EachCall(ctx context.Context, params ListCallsParams, fn func(Call) error) error {
	seen := make(map[string]bool)
	if params.Cursor != nil {
		seen[*params.Cursor] = true
	}
	for {
		page, err := c.ListCalls(ctx, params)
		if err != nil {
			return err
		}
		for _, call := range page.Calls {
			if err := fn(call); err != nil {
				return err
			}
		}
		if page.Next == nil || *page.Next == "" {
			return nil
		}
		if seen[*page.Next] {
			return fmt.Errorf("gearbox: the Calls cursor repeated: %q", *page.Next)
		}
		seen[*page.Next] = true
		params.Cursor = page.Next
	}
}

// UsageParams filters GET /v1/usage. Usage is not paginated.
type UsageParams struct {
	Caller   *string
	From     *time.Time
	To       *time.Time
	Alias    *string
	Family   *string
	Version  *string
	Provider *string
	Tags     []string
}

// Usage returns the Caller's cost and token totals per UTC day.
func (c *Client) Usage(ctx context.Context, params UsageParams) (*UsageReport, error) {
	query := url.Values{}
	addString(query, "caller", params.Caller)
	addTime(query, "from", params.From)
	addTime(query, "to", params.To)
	addString(query, "alias", params.Alias)
	addString(query, "family", params.Family)
	addString(query, "version", params.Version)
	addString(query, "provider", params.Provider)
	for _, tag := range params.Tags {
		query.Add("tag", tag)
	}

	resp, err := c.do(ctx, request{
		method: http.MethodGet,
		url:    withQuery(c.endpoint("v1", "usage"), query),
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeProblem(resp)
	}
	var report UsageReport
	if err := c.decodeJSON(resp.Body, &report); err != nil {
		return nil, err
	}
	return &report, nil
}

// SessionCallsParams pages GET /v1/sessions/{id}/calls.
type SessionCallsParams struct {
	Limit *int
	After *string
}

// SessionCalls returns one page of a Session's Calls. Follow SessionCalls.Next
// with After to read the next page.
func (c *Client) SessionCalls(ctx context.Context, sessionID string, params SessionCallsParams) (*SessionCalls, error) {
	query := url.Values{}
	addInt(query, "limit", params.Limit)
	addString(query, "after", params.After)

	resp, err := c.do(ctx, request{
		method: http.MethodGet,
		url:    withQuery(c.endpoint("v1", "sessions", sessionID, "calls"), query),
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeProblem(resp)
	}
	var page SessionCalls
	if err := c.decodeJSON(resp.Body, &page); err != nil {
		return nil, err
	}
	return &page, nil
}

// Aliases returns the Aliases, Selectors and explicit targets the Caller may
// use, with their effective profiles.
func (c *Client) Aliases(ctx context.Context) (*AliasesView, error) {
	resp, err := c.do(ctx, request{method: http.MethodGet, url: c.endpoint("v1", "aliases")})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeProblem(resp)
	}
	var view AliasesView
	if err := c.decodeJSON(resp.Body, &view); err != nil {
		return nil, err
	}
	return &view, nil
}

// RefreshCredential stores a Caller-scoped credential used by every queued and
// waiting Call of the Caller. The set must carry exactly the named provider's
// credential. A per-Call refresh is a same-key CreateCall attach instead.
func (c *Client) RefreshCredential(ctx context.Context, provider string, credentials Credentials) error {
	if provider == "" {
		return errors.New("gearbox: provider is empty")
	}
	if len(credentials) != 1 {
		return fmt.Errorf("gearbox: a credential refresh carries exactly one credential, got %d", len(credentials))
	}
	credential, ok := credentials[provider]
	if !ok {
		return fmt.Errorf("gearbox: a credential refresh for %q carries no %q credential", provider, provider)
	}
	value, err := Credentials{provider: credential}.header()
	if err != nil {
		return err
	}
	resp, err := c.do(ctx, request{
		method: http.MethodPut,
		url:    c.endpoint("v1", "credentials", provider),
		header: http.Header{"Gearbox-Credentials": {value}},
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return decodeProblem(resp)
	}
	return nil
}

func addString(values url.Values, key string, value *string) {
	if value != nil && *value != "" {
		values.Set(key, *value)
	}
}

func addTime(values url.Values, key string, value *time.Time) {
	if value != nil && !value.IsZero() {
		values.Set(key, value.Format(time.RFC3339))
	}
}

func addInt(values url.Values, key string, value *int) {
	if value != nil {
		values.Set(key, strconv.Itoa(*value))
	}
}

func withQuery(endpoint string, values url.Values) string {
	if len(values) == 0 {
		return endpoint
	}
	return endpoint + "?" + values.Encode()
}
