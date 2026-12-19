// Package contract is the Go half of the live contract suite.
//
// It runs against a real Gearbox and the reference provider stub in
// contract/stub; contract/README.md specifies the environment and what the
// suite proves. Nothing here runs in `just check`: the module is separate so
// the ordinary Go suite needs no server.
package contract

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/steadfast-ly/gearbox-sdk/gearbox"
)

// The environment the suite reads. GEARBOX_CA_FILE is optional; the rest are
// mandatory and a run without them fails rather than skips.
const (
	envURL       = "GEARBOX_URL"
	envCAFile    = "GEARBOX_CA_FILE"
	envKeySync   = "GEARBOX_KEY_SYNC"
	envKeyBulk   = "GEARBOX_KEY_BULK"
	envKeyStream = "GEARBOX_KEY_STREAM"
	envStubURL   = "GEARBOX_STUB_URL"

	// modelAlias is the Alias the Instance fragment grants both Callers.
	modelAlias = "contract"
)

type environment struct {
	URL       string
	CAFile    string
	KeySync   string
	KeyBulk   string
	KeyStream string
	StubURL   string
}

var testEnv environment

func loadEnvironment() (environment, []string) {
	e := environment{
		URL:       os.Getenv(envURL),
		CAFile:    os.Getenv(envCAFile),
		KeySync:   os.Getenv(envKeySync),
		KeyBulk:   os.Getenv(envKeyBulk),
		KeyStream: os.Getenv(envKeyStream),
		StubURL:   os.Getenv(envStubURL),
	}
	var missing []string
	for _, name := range []string{envURL, envKeySync, envKeyBulk, envKeyStream, envStubURL} {
		if os.Getenv(name) == "" {
			missing = append(missing, name)
		}
	}
	return e, missing
}

func TestMain(m *testing.M) {
	e, missing := loadEnvironment()
	if len(missing) > 0 {
		fmt.Fprintf(os.Stderr,
			"contract: set %s to run the live contract suite (see contract/README.md)\n",
			strings.Join(missing, ", "))
		os.Exit(1)
	}
	testEnv = e
	if os.Getenv("GEARBOX_CONTRACT_STREAM_CHILD_MARKER") != "" {
		if err := runStreamChild(); err != nil {
			fmt.Fprintln(os.Stderr, "contract stream child:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// newTransport trusts the server's CA and keeps the suite's HTTP behaviour
// independent of the ambient environment.
func newTransport(caFile string) http.RoundTripper {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if caFile == "" {
		return transport
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	pem, err := os.ReadFile(caFile)
	if err != nil {
		panic(fmt.Sprintf("contract: read %s: %v", caFile, err))
	}
	if !pool.AppendCertsFromPEM(pem) {
		panic(fmt.Sprintf("contract: %s carries no PEM certificate", caFile))
	}
	transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	return transport
}

func mustClient(t *testing.T, baseURL, key string, opts ...gearbox.Option) *gearbox.Client {
	t.Helper()
	options := []gearbox.Option{
		gearbox.WithTransport(newTransport(testEnv.CAFile)),
		gearbox.WithPollInterval(50*time.Millisecond, 250*time.Millisecond),
	}
	options = append(options, opts...)
	client, err := gearbox.New(baseURL, gearbox.StaticToken(key), options...)
	if err != nil {
		t.Fatalf("build client: %v", err)
	}
	return client
}

func uniqueMarker(t *testing.T) string {
	t.Helper()
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatalf("random marker: %v", err)
	}
	return "contract-" + hex.EncodeToString(b[:])
}

func textRequest(marker, text string) *gearbox.CallRequest {
	content := []gearbox.ContentBlock{{
		Type: gearbox.ContentBlockTypeText,
		Text: &text,
	}}
	return &gearbox.CallRequest{
		Model:    gearbox.Alias(modelAlias),
		Messages: []gearbox.Message{{Role: gearbox.MessageRoleUser, Content: content}},
	}
}

func asAsync(req *gearbox.CallRequest) {
	delivery := gearbox.CallRequestDeliveryAsync
	req.Delivery = &delivery
}

// callText joins a Call's text blocks. A text answer is one block, but the
// assertion does not depend on that.
func callText(t *testing.T, call *gearbox.Call) string {
	t.Helper()
	if call.Content == nil {
		t.Fatalf("call %s carries no content", call.Id)
	}
	var b strings.Builder
	for _, block := range *call.Content {
		if block.Type == gearbox.ResponseBlockTypeText && block.Text != nil {
			b.WriteString(*block.Text)
		}
	}
	return b.String()
}

func problemOf(t *testing.T, err error) *gearbox.Error {
	t.Helper()
	var problem *gearbox.Error
	if !errors.As(err, &problem) {
		t.Fatalf("error %v is not a *gearbox.Error", err)
	}
	return problem
}

// releaseHolds releases the HOLD turns carrying marker, so a failed test cannot
// leave a provider request behind. Releases are sticky per marker.
func releaseHolds(t *testing.T, marker string) {
	t.Helper()
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Post(strings.TrimRight(testEnv.StubURL, "/")+"/release?marker="+url.QueryEscape(marker), "application/json", nil)
	if err != nil {
		t.Logf("cleanup: release stub holds: %v", err)
		return
	}
	resp.Body.Close()
}

// waitTerminal waits for a Call the test left running to reach a terminal
// state. A bulk Caller's queue slot is freed only then, so the next bulk
// scenario starts from an empty queue.
func waitTerminal(t *testing.T, client *gearbox.Client, id string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := client.WaitCall(ctx, id); err != nil {
		t.Logf("cleanup: wait for %s: %v", id, err)
	}
}

// cancelAndWait ends a Call the test no longer needs and waits for the server
// to settle it, so a cancelled worker cannot outlive the test.
func cancelAndWait(t *testing.T, client *gearbox.Client, id string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := client.CancelCall(ctx, id); err != nil {
		t.Logf("cleanup: cancel %s: %v", id, err)
		return
	}
	if _, err := client.WaitCall(ctx, id); err != nil {
		t.Logf("cleanup: wait for %s: %v", id, err)
	}
}

// stubCall is one provider request the reference stub answered.
type stubCall struct {
	Index               int         `json:"index"`
	Route               string      `json:"route"`
	Stream              bool        `json:"stream"`
	TLS                 bool        `json:"tls"`
	AuthorizationSHA256 string      `json:"authorization_sha256"`
	Model               string      `json:"model"`
	LastUserText        string      `json:"last_user_text"`
	FinalRole           string      `json:"final_role"`
	ToolNames           []string    `json:"tool_names"`
	ToolResult          string      `json:"tool_result"`
	Media               []stubMedia `json:"media"`
	ResponseFormatType  string      `json:"response_format_type"`
	DelayMS             int         `json:"delay_ms"`
	Reply               string      `json:"reply"`
}

type stubMedia struct {
	Kind      string `json:"kind"`
	MediaType string `json:"media_type"`
	Size      int    `json:"size"`
	SHA256    string `json:"sha256"`
}

func stubCalls(t *testing.T) []stubCall {
	t.Helper()
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(strings.TrimRight(testEnv.StubURL, "/") + "/calls")
	if err != nil {
		t.Fatalf("read stub calls: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		t.Fatalf("stub /calls answered %d: %s", resp.StatusCode, body)
	}
	var body struct {
		Calls []stubCall `json:"calls"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode stub calls: %v", err)
	}
	return body.Calls
}

func stubCallsFor(t *testing.T, marker string) []stubCall {
	t.Helper()
	var found []stubCall
	for _, call := range stubCalls(t) {
		if strings.Contains(call.LastUserText, marker) {
			found = append(found, call)
		}
	}
	return found
}

func stubCallFor(t *testing.T, marker string) stubCall {
	t.Helper()
	found := stubCallsFor(t, marker)
	if len(found) != 1 {
		t.Fatalf("provider saw %d requests for %s, want 1", len(found), marker)
	}
	return found[0]
}
