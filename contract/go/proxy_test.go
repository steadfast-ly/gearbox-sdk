package contract

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// rewritingProxy is the test server plus the GETs it has forwarded to a Call.
type rewritingProxy struct {
	*httptest.Server
	mu   sync.Mutex
	gets int
}

func (p *rewritingProxy) callGets() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.gets
}

// newRewritingProxy forwards every request to target and replaces old with new
// in each response body. It is the in-test proxy the unknown-enum scenario
// uses: the SDK must see a value this build has never heard of.
func newRewritingProxy(t *testing.T, target, caFile, old, replacement string) *rewritingProxy {
	t.Helper()
	proxy := &rewritingProxy{}
	upstream := &http.Client{
		Transport: newTransport(caFile),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/calls/") {
			proxy.mu.Lock()
			proxy.gets++
			proxy.mu.Unlock()
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read body", http.StatusBadRequest)
			return
		}
		url := strings.TrimRight(target, "/") + r.URL.RequestURI()
		request, err := http.NewRequestWithContext(r.Context(), r.Method, url, bytes.NewReader(body))
		if err != nil {
			http.Error(w, "build upstream request", http.StatusBadGateway)
			return
		}
		request.Header = r.Header.Clone()
		response, err := upstream.Do(request)
		if err != nil {
			http.Error(w, "upstream request failed", http.StatusBadGateway)
			return
		}
		defer response.Body.Close()
		payload, err := io.ReadAll(response.Body)
		if err != nil {
			http.Error(w, "read upstream response", http.StatusBadGateway)
			return
		}
		payload = bytes.ReplaceAll(payload, []byte(old), []byte(replacement))
		for key, values := range response.Header {
			if key == "Content-Length" {
				continue
			}
			w.Header()[key] = values
		}
		w.WriteHeader(response.StatusCode)
		_, _ = w.Write(payload)
	})
	proxy.Server = httptest.NewServer(handler)
	t.Cleanup(proxy.Server.Close)
	return proxy
}
