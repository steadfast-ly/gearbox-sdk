package contract

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/steadfast-ly/gearbox-sdk/gearbox"
)

// a. A sync Call answers 200 with a terminal Call.
func TestSyncCreate(t *testing.T) {
	client := mustClient(t, testEnv.URL, testEnv.KeySync)
	marker := uniqueMarker(t)

	result, err := client.CreateCall(testContext(t), textRequest(marker, marker+" hello"))
	if err != nil {
		t.Fatalf("CreateCall: %v", err)
	}
	if result.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", result.StatusCode)
	}
	if result.Call.State != gearbox.CallStateSucceeded {
		t.Fatalf("state = %s, want succeeded", result.Call.State)
	}
	if got := callText(t, result.Call); got != "stub answer" {
		t.Errorf("content = %q, want the stub's answer", got)
	}
	if result.Call.StopReason == nil || *result.Call.StopReason != gearbox.CallStopReasonEndTurn {
		t.Errorf("stop_reason = %v, want end_turn", result.Call.StopReason)
	}
	if result.Call.Usage == nil || result.Call.Usage.Input == 0 || result.Call.Usage.Output == 0 {
		t.Errorf("usage = %+v, want the provider's token counts", result.Call.Usage)
	}
	if result.Call.Charge <= 0 {
		t.Errorf("charge = %d, want a positive charge", result.Call.Charge)
	}
}

// b. An async Call answers 202 and WaitCall follows it to a terminal state.
func TestAsyncCreateThenWait(t *testing.T) {
	client := mustClient(t, testEnv.URL, testEnv.KeySync)
	marker := uniqueMarker(t)

	req := textRequest(marker, marker+" async")
	asAsync(req)
	ctx := testContext(t)
	result, err := client.CreateCall(ctx, req)
	if err != nil {
		t.Fatalf("CreateCall: %v", err)
	}
	if result.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", result.StatusCode)
	}
	if result.Call.State.Terminal() {
		t.Fatalf("state = %s, want a non-terminal accepted Call", result.Call.State)
	}

	call, err := client.WaitCall(ctx, result.Call.Id.String())
	if err != nil {
		t.Fatalf("WaitCall: %v", err)
	}
	if call.State != gearbox.CallStateSucceeded {
		t.Fatalf("state = %s, want succeeded", call.State)
	}
	if got := callText(t, call); got != "stub answer" {
		t.Errorf("content = %q, want the stub's answer", got)
	}
}

// c. Run accepts and follows a Call in one call.
func TestRun(t *testing.T) {
	client := mustClient(t, testEnv.URL, testEnv.KeySync)
	marker := uniqueMarker(t)

	result, err := client.Run(testContext(t), textRequest(marker, marker+" run"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", result.StatusCode)
	}
	if result.Call.State != gearbox.CallStateSucceeded {
		t.Fatalf("state = %s, want succeeded", result.Call.State)
	}
	if got := callText(t, result.Call); got != "stub answer" {
		t.Errorf("content = %q, want the stub's answer", got)
	}
}

// c2. Run follows an async Call: it must poll at least once and return a
// succeeded terminal result.
func TestRunFollowsAnAsyncCall(t *testing.T) {
	spy := &pollSpy{next: newTransport(testEnv.CAFile)}
	client := mustClient(t, testEnv.URL, testEnv.KeySync, gearbox.WithTransport(spy))
	marker := uniqueMarker(t)

	req := textRequest(marker, marker+" run async")
	asAsync(req)
	result, err := client.Run(testContext(t), req)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", result.StatusCode)
	}
	if result.Call.State != gearbox.CallStateSucceeded {
		t.Fatalf("state = %s, want succeeded", result.Call.State)
	}
	if got := spy.polls(); got < 1 {
		t.Fatalf("Run returned without polling an async Call (%d GETs)", got)
	}
}

// d. A replay of the same key and body re-attaches; a different body conflicts.
func TestIdempotentReplay(t *testing.T) {
	client := mustClient(t, testEnv.URL, testEnv.KeySync)
	marker := uniqueMarker(t)
	ctx := testContext(t)

	key, err := gearbox.NewIdempotencyKey()
	if err != nil {
		t.Fatalf("NewIdempotencyKey: %v", err)
	}
	req := textRequest(marker, marker+" replay")

	first, err := client.CreateCall(ctx, req, gearbox.WithIdempotencyKey(key))
	if err != nil {
		t.Fatalf("first CreateCall: %v", err)
	}
	second, err := client.CreateCall(ctx, req, gearbox.WithIdempotencyKey(key))
	if err != nil {
		t.Fatalf("replayed CreateCall: %v", err)
	}
	if first.Call.Id != second.Call.Id {
		t.Errorf("replay id = %s, want the first Call's %s", second.Call.Id, first.Call.Id)
	}
	if first.StatusCode != http.StatusOK || second.StatusCode != http.StatusOK {
		t.Errorf("statuses = %d, %d, want 200 and 200", first.StatusCode, second.StatusCode)
	}
	if got := len(stubCallsFor(t, marker)); got != 1 {
		t.Fatalf("provider dispatches for %s = %d, want 1: a replay must not re-dispatch", marker, got)
	}

	conflict := textRequest(marker, marker+" different body")
	_, err = client.CreateCall(ctx, conflict, gearbox.WithIdempotencyKey(key))
	if err == nil {
		t.Fatal("a reused key with a different body was accepted")
	}
	if !errors.Is(err, gearbox.ErrIdempotencyConflict) {
		t.Errorf("error = %v, want ErrIdempotencyConflict", err)
	}
	problem := problemOf(t, err)
	if problem.Status != http.StatusConflict {
		t.Errorf("status = %d, want 409", problem.Status)
	}
	if problem.ProblemType() != "idempotency_conflict" {
		t.Errorf("problem type = %q, want idempotency_conflict", problem.ProblemType())
	}
	if got := len(stubCallsFor(t, marker)); got != 1 {
		t.Errorf("provider dispatches after the conflict = %d, want 1", got)
	}
}

// e. output_schema returns the validated output.
func TestOutputSchema(t *testing.T) {
	client := mustClient(t, testEnv.URL, testEnv.KeySync)
	marker := uniqueMarker(t)

	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"summary": map[string]any{"type": "string"},
			"score":   map[string]any{"type": "integer"},
		},
		"required":             []string{"summary", "score"},
		"additionalProperties": false,
	}
	req := textRequest(marker, marker+" structured")
	req.OutputSchema = &schema

	result, err := client.Run(testContext(t), req)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Call.State != gearbox.CallStateSucceeded {
		t.Fatalf("state = %s, want succeeded", result.Call.State)
	}
	output, ok := result.Call.Output.(map[string]any)
	if !ok {
		t.Fatalf("output = %#v, want the validated JSON object", result.Call.Output)
	}
	if output["summary"] != "stub" || output["score"] != float64(1) {
		t.Errorf("output = %v, want the stub's schema instance", output)
	}
	if result.Call.Validity == nil {
		t.Error("validity is nil on a structured Call")
	}
	if record := stubCallFor(t, marker); record.ResponseFormatType != "json_schema" {
		t.Errorf("provider response_format = %q, want json_schema", record.ResponseFormatType)
	}
}

// f. A supplied credential reaches the provider, and no SDK surface prints it.
func TestSuppliedCredentials(t *testing.T) {
	client := mustClient(t, testEnv.URL, testEnv.KeySync)
	marker := uniqueMarker(t)
	secret := "contract-supplied-" + marker
	credentials := gearbox.Credentials{"openai": gearbox.APIKey(secret)}
	ctx := testContext(t)

	result, err := client.CreateCall(ctx, textRequest(marker, marker+" credentials"),
		gearbox.WithCallCredentials(credentials))
	if err != nil {
		t.Fatalf("CreateCall with a supplied credential: %v", err)
	}
	if result.Call.State != gearbox.CallStateSucceeded {
		t.Fatalf("state = %s, want succeeded", result.Call.State)
	}

	record := stubCallFor(t, marker)
	sum := sha256.Sum256([]byte("Bearer " + secret))
	if want := hex.EncodeToString(sum[:]); record.AuthorizationSHA256 != want {
		t.Errorf("provider Authorization digest = %s, want %s (the supplied key)", record.AuthorizationSHA256, want)
	}

	badRequest := &gearbox.CallRequest{Model: gearbox.Alias(modelAlias)}
	_, err = client.CreateCall(ctx, badRequest, gearbox.WithCallCredentials(credentials))
	if !errors.Is(err, gearbox.ErrRequestInvalid) {
		t.Fatalf("error = %v, want ErrRequestInvalid", err)
	}

	var logbuf strings.Builder
	logger := slog.New(slog.NewTextHandler(&logbuf, nil))
	logger.Info("credentials", "set", credentials, "one", credentials["openai"], "client", client, "result", result)

	encoded, marshalErr := json.Marshal(credentials)
	if marshalErr != nil {
		t.Fatalf("marshal credentials: %v", marshalErr)
	}
	surfaces := map[string]string{
		"error":            fmt.Sprintf("%v", err),
		"error verbose":    fmt.Sprintf("%+v", err),
		"error Go-syntax":  fmt.Sprintf("%#v", err),
		"error string":     err.Error(),
		"error quoted":     fmt.Sprintf("%q", err),
		"credentials":      fmt.Sprintf("%v %+v %#v", credentials, credentials, credentials),
		"credential":       fmt.Sprintf("%v %+v %#v", credentials["openai"], credentials["openai"], credentials["openai"]),
		"client":           fmt.Sprintf("%v %+v %#v", client, client, client),
		"result":           fmt.Sprintf("%v %+v %#v", result, result, result),
		"credentials JSON": string(encoded),
		"slog":             logbuf.String(),
		"stub record":      fmt.Sprintf("%+v %#v", record, record),
	}
	for name, surface := range surfaces {
		if strings.Contains(surface, secret) {
			t.Errorf("%s prints the supplied key", name)
		}
	}
}

// g. CancelSession repeats until the server reports no more open Calls, and the
// client really sends more than one request.
func TestSessionCancelLoop(t *testing.T) {
	spy := &sessionCancelSpy{next: newTransport(testEnv.CAFile)}
	client := mustClient(t, testEnv.URL, testEnv.KeySync, gearbox.WithTransport(spy))
	marker := uniqueMarker(t)
	session := "contract-session-" + marker
	ctx := testContext(t)
	t.Cleanup(func() { releaseHolds(t, marker) })

	ids := make([]string, 0, 3)
	for i := range 3 {
		req := textRequest(marker, "HOLD "+marker+fmt.Sprintf(" call %d", i))
		asAsync(req)
		req.Session = &session
		result, err := client.CreateCall(ctx, req)
		if err != nil {
			t.Fatalf("CreateCall %d: %v", i, err)
		}
		if result.StatusCode != http.StatusAccepted {
			t.Fatalf("CreateCall %d status = %d, want 202", i, result.StatusCode)
		}
		ids = append(ids, result.Call.Id.String())
	}

	cancel, err := client.CancelSession(ctx, session)
	if err != nil {
		t.Fatalf("CancelSession: %v", err)
	}
	if sent := spy.sessionCancels(); sent < 2 {
		t.Fatalf("CancelSession sent %d request(s) for 3 Calls; the server must run with a Session-cancel batch of 1 (see contract/README.md)", sent)
	}
	releaseHolds(t, marker)
	if cancel.Cancelled != 3 {
		t.Errorf("cancelled = %d, want 3", cancel.Cancelled)
	}
	if cancel.More {
		t.Error("more = true after the final batch")
	}
	if len(cancel.Calls) != 3 {
		t.Errorf("calls = %d, want 3 distinct Calls", len(cancel.Calls))
	}

	for _, id := range ids {
		call, err := client.WaitCall(ctx, id)
		if err != nil {
			t.Fatalf("WaitCall %s: %v", id, err)
		}
		if call.State != gearbox.CallStateCancelled {
			t.Errorf("call %s state = %s, want cancelled", id, call.State)
		}
	}

	summary, err := client.GetSession(ctx, session)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if summary.Count != 3 || summary.States[string(gearbox.CallStateCancelled)] != 3 {
		t.Errorf("session summary = %+v, want 3 cancelled Calls", summary)
	}
}

// c3. A provider refusal ends the Call failed, and the SDK surfaces the typed
// error rather than a transport failure.
func TestFailedCall(t *testing.T) {
	client := mustClient(t, testEnv.URL, testEnv.KeySync)
	ctx := testContext(t)
	syncMarker := uniqueMarker(t)
	asyncMarker := uniqueMarker(t)

	result, err := client.Run(ctx, textRequest(syncMarker, "FAIL "+syncMarker))
	if err != nil {
		t.Fatalf("Run returned a transport error for a failed Call: %v", err)
	}
	if result.Call.State != gearbox.CallStateFailed {
		t.Fatalf("state = %s, want failed", result.Call.State)
	}
	if result.Call.Error == nil {
		t.Fatal("a failed Call carries no error")
	}
	if result.Call.Error.Status != http.StatusUnprocessableEntity {
		t.Errorf("error status = %d, want 422", result.Call.Error.Status)
	}
	if !strings.HasSuffix(result.Call.Error.Type, "/request_error") {
		t.Errorf("error type = %q, want the request_error problem", result.Call.Error.Type)
	}
	if result.Call.StopReason != nil {
		t.Errorf("stop_reason = %v, want none on a failed Call", result.Call.StopReason)
	}
	if got := stubCallsFor(t, syncMarker); len(got) != 1 || got[0].Reply != "error" {
		t.Errorf("provider dispatches for %s = %+v, want one error reply", syncMarker, got)
	}

	req := textRequest(asyncMarker, "FAIL "+asyncMarker)
	asAsync(req)
	created, err := client.CreateCall(ctx, req)
	if err != nil {
		t.Fatalf("CreateCall: %v", err)
	}
	call, err := client.WaitCall(ctx, created.Call.Id.String())
	if err != nil {
		t.Fatalf("WaitCall: %v", err)
	}
	if call.State != gearbox.CallStateFailed || call.Error == nil {
		t.Fatalf("WaitCall = %+v, want a failed Call with its error", call)
	}
	if got := stubCallsFor(t, asyncMarker); len(got) != 1 || got[0].Reply != "error" {
		t.Errorf("provider dispatches for %s = %+v, want one error reply", asyncMarker, got)
	}
}

// c4. A provider `length` finish is a succeeded Call with max_tokens.
func TestLengthStop(t *testing.T) {
	client := mustClient(t, testEnv.URL, testEnv.KeySync)
	marker := uniqueMarker(t)

	result, err := client.Run(testContext(t), textRequest(marker, "LENGTH "+marker))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Call.State != gearbox.CallStateSucceeded {
		t.Fatalf("state = %s, want succeeded", result.Call.State)
	}
	if result.Call.StopReason == nil || *result.Call.StopReason != gearbox.CallStopReasonMaxTokens {
		t.Errorf("stop_reason = %v, want max_tokens", result.Call.StopReason)
	}
	if got := callText(t, result.Call); got != "stub answer" {
		t.Errorf("content = %q, want the stub's answer", got)
	}
}

// h1. A malformed request is a typed 400.
func TestRequestInvalid(t *testing.T) {
	client := mustClient(t, testEnv.URL, testEnv.KeySync)

	_, err := client.CreateCall(testContext(t), &gearbox.CallRequest{Model: gearbox.Alias(modelAlias)})
	if err == nil {
		t.Fatal("a request with no messages was accepted")
	}
	if !errors.Is(err, gearbox.ErrRequestInvalid) {
		t.Errorf("error = %v, want ErrRequestInvalid", err)
	}
	problem := problemOf(t, err)
	if problem.Status != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", problem.Status)
	}
	if problem.ProblemType() != "request_invalid" {
		t.Errorf("problem type = %q, want request_invalid", problem.ProblemType())
	}
}

// h2. A bulk Caller at its queue depth answers 429 queue_full with Retry-After.
func TestBulkQueueFull(t *testing.T) {
	bulk := mustClient(t, testEnv.URL, testEnv.KeyBulk, gearbox.WithRetries(0))
	marker := uniqueMarker(t)
	ctx := testContext(t)

	slow := textRequest(marker, "SLOW "+marker)
	asAsync(slow)
	first, err := bulk.CreateCall(ctx, slow)
	if err != nil {
		t.Fatalf("first bulk CreateCall: %v", err)
	}
	t.Cleanup(func() { waitTerminal(t, bulk, first.Call.Id.String()) })
	if first.StatusCode != http.StatusAccepted {
		t.Fatalf("first bulk status = %d, want 202", first.StatusCode)
	}

	second := textRequest(marker, marker+" second")
	asAsync(second)
	_, err = bulk.CreateCall(ctx, second)
	if err == nil {
		t.Fatal("a second bulk Call was accepted past the queue depth")
	}
	if !errors.Is(err, gearbox.ErrQueueFull) {
		t.Errorf("error = %v, want ErrQueueFull", err)
	}
	problem := problemOf(t, err)
	if problem.Status != http.StatusTooManyRequests {
		t.Errorf("status = %d, want 429", problem.Status)
	}
	if problem.RetryAfter <= 0 {
		t.Errorf("retry_after = %s, want the server's hint", problem.RetryAfter)
	}
	if depth, ok := problem.Extensions["queue_depth"].(float64); !ok || depth != 1 {
		t.Errorf("queue_depth = %v, want 1", problem.Extensions["queue_depth"])
	}
}

// i. An unknown response enum decodes, prints, and stays non-terminal.
func TestUnknownEnum(t *testing.T) {
	client := mustClient(t, testEnv.URL, testEnv.KeySync)
	marker := uniqueMarker(t)
	ctx := testContext(t)

	result, err := client.CreateCall(ctx, textRequest(marker, marker+" enum"))
	if err != nil {
		t.Fatalf("CreateCall: %v", err)
	}

	proxy := newRewritingProxy(t, testEnv.URL, testEnv.CAFile,
		`"state":"succeeded"`, `"state":"future_state"`)
	proxied := mustClient(t, proxy.URL, testEnv.KeySync,
		gearbox.WithPollInterval(20*time.Millisecond, 50*time.Millisecond))

	call, err := proxied.GetCall(ctx, result.Call.Id.String())
	if err != nil {
		t.Fatalf("GetCall through the rewriting proxy: %v", err)
	}
	if call.State != gearbox.CallState("future_state") {
		t.Fatalf("state = %q, want the rewritten future_state", call.State)
	}
	if call.State.Known() {
		t.Error("an unknown state reports Known() = true")
	}
	if call.State.Terminal() {
		t.Error("an unknown state reports Terminal() = true")
	}
	if call.State.String() != "future_state" {
		t.Errorf("String() = %q, want future_state", call.State.String())
	}

	before := proxy.callGets()
	waitCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	if _, err := proxied.WaitCall(waitCtx, result.Call.Id.String()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitCall error = %v, want context.DeadlineExceeded", err)
	}
	if got := proxy.callGets() - before; got < 2 {
		t.Fatalf("WaitCall stopped after %d GET(s); an unknown state must keep polling", got)
	}

	control, err := client.GetCall(ctx, result.Call.Id.String())
	if err != nil {
		t.Fatalf("control GetCall: %v", err)
	}
	if control.State != gearbox.CallStateSucceeded || !control.State.Known() {
		t.Errorf("control state = %q, want a known succeeded", control.State)
	}
}

// j. Cancelling the context ends a WaitCall with the context's error.
func TestContextCancelMidWait(t *testing.T) {
	client := mustClient(t, testEnv.URL, testEnv.KeySync)
	marker := uniqueMarker(t)
	ctx := testContext(t)

	req := textRequest(marker, "SLOW "+marker)
	asAsync(req)
	result, err := client.CreateCall(ctx, req)
	if err != nil {
		t.Fatalf("CreateCall: %v", err)
	}
	t.Cleanup(func() { cancelAndWait(t, client, result.Call.Id.String()) })

	waitCtx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
	defer cancel()
	_, err = client.WaitCall(waitCtx, result.Call.Id.String())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitCall error = %v, want context.DeadlineExceeded", err)
	}
}
