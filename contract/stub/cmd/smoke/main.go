// Command smoke sends one streamed Call for a format and asserts the relayed
// events and the stub's record.
package main

import (
	"bufio"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
)

type formatSpec struct {
	family, version, provider, route string
	credentialHeader                 string
	bearerSecret                     string
	requireTLS                       bool
}

const bedrockCredentialSecret = "bedrock-api-key-stub!"

var formats = map[string]formatSpec{
	"anthropic": {"stream-stub", "1", "anthropic", "/v1/messages", "", "", false},
	"openai":    {"stream-stub", "1", "openai", "/v1/chat/completions", "", "", false},
	"bedrock": {
		family:           "stream-stub",
		version:          "1",
		provider:         "bedrock",
		route:            "/model/contract-model/converse-stream",
		credentialHeader: `bedrock="` + bedrockCredentialSecret + `";type="bedrock-short-term"`,
		bearerSecret:     bedrockCredentialSecret,
		requireTLS:       true,
	},
}

func main() {
	format := flag.String("format", "anthropic", "stream format to smoke")
	flag.Parse()
	if err := run(*format); err != nil {
		fmt.Fprintf(os.Stderr, "contract-smoke: %v\n", err)
		os.Exit(1)
	}
}

func run(format string) error {
	spec, ok := formats[format]
	if !ok {
		return fmt.Errorf("unknown format %q (supported: anthropic, bedrock, openai)", format)
	}
	base, key, stub := os.Getenv("GEARBOX_URL"), os.Getenv("GEARBOX_KEY_STREAM"), os.Getenv("GEARBOX_STUB_URL")
	if base == "" || key == "" || stub == "" {
		return fmt.Errorf("set GEARBOX_URL, GEARBOX_KEY_STREAM and GEARBOX_STUB_URL")
	}
	client, err := newClient(os.Getenv("GEARBOX_CA_FILE"))
	if err != nil {
		return err
	}
	body := fmt.Sprintf(`{"model":{"family":%q,"version":%q,"provider":%q},"delivery":"stream","messages":[{"role":"user","content":[{"type":"text","text":"hello"}]}]}`,
		spec.family, spec.version, spec.provider)
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(base, "/")+"/v1/calls", strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Idempotency-Key", "contract-smoke-"+format)
	if spec.credentialHeader != "" {
		req.Header.Set("Gearbox-Credentials", spec.credentialHeader)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("POST /v1/calls: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return fmt.Errorf("POST /v1/calls answered %d: %s", resp.StatusCode, raw)
	}
	if got := resp.Header.Get("Content-Type"); got != "text/event-stream" {
		return fmt.Errorf("POST /v1/calls Content-Type = %q, want text/event-stream", got)
	}

	var events []string
	var callID, state, event, data string
	var sawDelta bool
	var attempts int
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case line == "":
			if event == "" && data == "" {
				continue
			}
			events = append(events, event)
			fmt.Printf("event: %s\n", event)
			switch event {
			case "call.start":
				var ev struct {
					ID string `json:"id"`
				}
				if err := json.Unmarshal([]byte(data), &ev); err != nil {
					return fmt.Errorf("decode call.start: %w", err)
				}
				callID = ev.ID
			case "block.delta":
				sawDelta = true
			case "call.end":
				var ev struct {
					State    string            `json:"state"`
					Attempts []json.RawMessage `json:"attempts"`
				}
				if err := json.Unmarshal([]byte(data), &ev); err != nil {
					return fmt.Errorf("decode call.end: %w", err)
				}
				state, attempts = ev.State, len(ev.Attempts)
			}
			event, data = "", ""
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			data = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read stream: %w", err)
	}
	if len(events) == 0 || events[0] != "call.start" || callID == "" {
		return fmt.Errorf("stream opened with %v (id %q), want call.start with an id", events, callID)
	}
	if !sawDelta {
		return fmt.Errorf("stream saw no block.delta; events = %v", events)
	}
	if events[len(events)-1] != "call.end" || state != "succeeded" || attempts < 1 {
		return fmt.Errorf("stream ended with %q state %q (%d Attempts), want call.end succeeded; events = %v",
			events[len(events)-1], state, attempts, events)
	}
	fmt.Printf("events: %s\ncall id: %s\ncall.end state: %s attempts: %d\n",
		strings.Join(events, ", "), callID, state, attempts)

	var readBack struct {
		State    string            `json:"state"`
		Attempts []json.RawMessage `json:"attempts"`
	}
	if err := getJSON(client, strings.TrimRight(base, "/")+"/v1/calls/"+callID, "Bearer "+key, &readBack); err != nil {
		return err
	}
	if readBack.State != "succeeded" || len(readBack.Attempts) != attempts {
		return fmt.Errorf("read-back = %s with %d Attempts, want succeeded with %d",
			readBack.State, len(readBack.Attempts), attempts)
	}
	fmt.Printf("read-back state: %s attempts: %d\n", readBack.State, len(readBack.Attempts))

	var stubBody struct {
		Calls []struct {
			Route               string `json:"route"`
			Stream              bool   `json:"stream"`
			TLS                 bool   `json:"tls"`
			AuthorizationSHA256 string `json:"authorization_sha256"`
		} `json:"calls"`
	}
	if err := getJSON(client, strings.TrimRight(stub, "/")+"/calls", "", &stubBody); err != nil {
		return err
	}
	wantAuth := ""
	if spec.bearerSecret != "" {
		wantAuth = sha256Hex("Bearer " + spec.bearerSecret)
	}
	found, routeFound := 0, 0
	for _, c := range stubBody.Calls {
		if !c.Stream || c.Route != spec.route {
			continue
		}
		routeFound++
		if spec.requireTLS && !c.TLS {
			continue
		}
		if wantAuth != "" && c.AuthorizationSHA256 != wantAuth {
			continue
		}
		found++
	}
	if found == 0 {
		if routeFound == 0 {
			return fmt.Errorf("stub recorded no stream request on %s", spec.route)
		}
		return fmt.Errorf("stub recorded %d stream request(s) on %s, none with tls=%v and the expected bearer digest",
			routeFound, spec.route, spec.requireTLS)
	}
	fmt.Printf("stub recorded stream requests on %s: %d (tls=%v)\n", spec.route, found, spec.requireTLS)
	return nil
}

func sha256Hex(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func getJSON(client *http.Client, url, authorization string, out any) error {
	req, err := http.NewRequest(http.MethodGet, url, http.NoBody)
	if err != nil {
		return err
	}
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("GET %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return fmt.Errorf("GET %s answered %d: %s", url, resp.StatusCode, raw)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func newClient(caFile string) (*http.Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if caFile == "" {
		return &http.Client{Transport: transport}, nil
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("read GEARBOX_CA_FILE: %w", err)
	}
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("GEARBOX_CA_FILE %s carries no PEM certificate", caFile)
	}
	transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	return &http.Client{Transport: transport}, nil
}
