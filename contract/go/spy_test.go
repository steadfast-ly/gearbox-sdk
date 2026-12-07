package contract

import (
	"net/http"
	"strings"
	"sync"
)

// sessionCancelSpy counts the Session-cancel requests the client sends, so the
// scenario proves the loop by observation rather than by a declared setting.
type sessionCancelSpy struct {
	next  http.RoundTripper
	mu    sync.Mutex
	count int
}

func (s *sessionCancelSpy) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodDelete &&
		strings.HasPrefix(req.URL.Path, "/v1/sessions/") &&
		strings.HasSuffix(req.URL.Path, "/calls") {
		s.mu.Lock()
		s.count++
		s.mu.Unlock()
	}
	return s.next.RoundTrip(req)
}

func (s *sessionCancelSpy) sessionCancels() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.count
}

// pollSpy counts the GETs a client sends to one Call, so a Run scenario proves
// it actually followed the accepted Call rather than returning the 202.
type pollSpy struct {
	next  http.RoundTripper
	mu    sync.Mutex
	count int
}

func (s *pollSpy) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/v1/calls/") {
		s.mu.Lock()
		s.count++
		s.mu.Unlock()
	}
	return s.next.RoundTrip(req)
}

func (s *pollSpy) polls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.count
}
