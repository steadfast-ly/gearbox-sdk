package gearbox

import (
	"context"
	"errors"
	"fmt"
	"net/http"
)

// ErrCancelSessionIncomplete reports that CancelSession stopped at its page
// bound while the server still had Calls to touch. The returned SessionCancel
// holds what the completed pages cancelled; call again to continue.
var ErrCancelSessionIncomplete = errors.New("gearbox: session cancel page bound reached")

// CancelSessionOption configures one CancelSession.
type CancelSessionOption func(*cancelSessionOptions)

type cancelSessionOptions struct {
	maxPages int
}

// WithMaxPages bounds how many cancel batches CancelSession sends.
func WithMaxPages(pages int) CancelSessionOption {
	return func(o *cancelSessionOptions) {
		if pages > 0 {
			o.maxPages = pages
		}
	}
}

// GetSession summarises a Session: per-state counts and its total charge.
func (c *Client) GetSession(ctx context.Context, id string) (*Session, error) {
	resp, err := c.do(ctx, request{method: http.MethodGet, url: c.endpoint("v1", "sessions", id)})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeProblem(resp)
	}
	var session Session
	if err := c.decodeJSON(resp.Body, &session); err != nil {
		return nil, err
	}
	return &session, nil
}

// CancelSession cancels every non-terminal Call of a Session. The server
// processes a bounded batch per request and sets `more` while Calls with no
// cancel intent remain, so this repeats the DELETE until `more` is false or the
// page bound is reached.
func (c *Client) CancelSession(ctx context.Context, id string, opts ...CancelSessionOption) (*SessionCancel, error) {
	o := cancelSessionOptions{maxPages: 100}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	total := &SessionCancel{}
	index := make(map[string]int)
	for range o.maxPages {
		resp, err := c.do(ctx, request{method: http.MethodDelete, url: c.endpoint("v1", "sessions", id, "calls")})
		if err != nil {
			return total, err
		}
		if resp.StatusCode != http.StatusOK {
			problem := decodeProblem(resp)
			resp.Body.Close()
			return total, problem
		}
		var batch SessionCancel
		decodeErr := c.decodeJSON(resp.Body, &batch)
		resp.Body.Close()
		if decodeErr != nil {
			return total, decodeErr
		}
		total.Cancelled += batch.Cancelled
		for _, call := range batch.Calls {
			id := call.Id.String()
			if i, ok := index[id]; ok {
				total.Calls[i] = call
				continue
			}
			index[id] = len(total.Calls)
			total.Calls = append(total.Calls, call)
		}
		total.More = batch.More
		if !batch.More {
			return total, nil
		}
	}
	return total, fmt.Errorf("%w after %d requests", ErrCancelSessionIncomplete, o.maxPages)
}
