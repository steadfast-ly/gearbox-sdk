package gearbox_test

import (
	"encoding/json"
	"testing"

	"github.com/steadfast-ly/gearbox-sdk/gearbox"
)

func TestOpenEnumsDecodeUnknownValues(t *testing.T) {
	t.Run("Call state, flags and stop reason", func(t *testing.T) {
		var call gearbox.Call
		mustDecode(t, `{
			"id":"11111111-1111-4111-8111-111111111111",
			"state":"future_state",
			"charge":0,
			"ambiguous":false,
			"flags":["future_flag"],
			"resolved":{"chain":[],"catalog_revision":"r","price_revision":"p"},
			"attempts":[],
			"stop_reason":"future_stop"
		}`, &call)
		if call.State != gearbox.CallState("future_state") {
			t.Fatalf("state = %q", call.State)
		}
		if len(call.Flags) != 1 || call.Flags[0] != gearbox.CallFlag("future_flag") {
			t.Fatalf("flags = %v", call.Flags)
		}
		if call.StopReason == nil || *call.StopReason != gearbox.CallStopReason("future_stop") {
			t.Fatalf("stop_reason = %v", call.StopReason)
		}
	})

	t.Run("Attempt purpose, state, outcome and credential source", func(t *testing.T) {
		var attempt gearbox.Attempt
		mustDecode(t, `{
			"number":1,
			"purpose":"future_purpose",
			"rung":0,
			"deployment":"anthropic",
			"state":"future_state",
			"charge":0,
			"outcome":"future_outcome",
			"credential_source":"future_source"
		}`, &attempt)
		if attempt.Purpose != gearbox.AttemptPurpose("future_purpose") {
			t.Fatalf("purpose = %q", attempt.Purpose)
		}
		if attempt.State != gearbox.AttemptState("future_state") {
			t.Fatalf("state = %q", attempt.State)
		}
		if attempt.Outcome == nil || *attempt.Outcome != gearbox.AttemptOutcome("future_outcome") {
			t.Fatalf("outcome = %v", attempt.Outcome)
		}
		if attempt.CredentialSource == nil || *attempt.CredentialSource != gearbox.AttemptCredentialSource("future_source") {
			t.Fatalf("credential_source = %v", attempt.CredentialSource)
		}
	})

	t.Run("Rung validity modes", func(t *testing.T) {
		var validity gearbox.RungValidity
		mustDecode(t, `{"rung":0,"deployment":"d","mode":"future_mode","used_mode":"future_used"}`, &validity)
		if validity.Mode != gearbox.RungValidityMode("future_mode") {
			t.Fatalf("mode = %q", validity.Mode)
		}
		if validity.UsedMode == nil || *validity.UsedMode != gearbox.RungValidityUsedMode("future_used") {
			t.Fatalf("used_mode = %v", validity.UsedMode)
		}
	})

	t.Run("Response block type", func(t *testing.T) {
		var block gearbox.ResponseBlock
		mustDecode(t, `{"type":"future_block"}`, &block)
		if block.Type != gearbox.ResponseBlockType("future_block") {
			t.Fatalf("type = %q", block.Type)
		}
	})

	t.Run("Dropped block kind", func(t *testing.T) {
		var block gearbox.DroppedBlock
		mustDecode(t, `{"kind":"future_kind"}`, &block)
		if block.Kind != gearbox.DroppedBlockKind("future_kind") {
			t.Fatalf("kind = %q", block.Kind)
		}
	})

	t.Run("Media source type", func(t *testing.T) {
		var source gearbox.MediaSource
		mustDecode(t, `{"type":"future","media_type":"image/png"}`, &source)
		if source.Type != gearbox.MediaSourceType("future") {
			t.Fatalf("type = %q", source.Type)
		}
	})

	t.Run("Webhook event type", func(t *testing.T) {
		var event gearbox.WebhookEvent
		mustDecode(t, `{
			"type":"future.event",
			"caller":"caller",
			"id":"11111111-1111-4111-8111-111111111111",
			"occurredAt":"2026-12-07T00:00:00Z",
			"schemaVersion":1,
			"call":{"id":"11111111-1111-4111-8111-111111111111","state":"succeeded","charge":0,"ambiguous":false,"flags":[],"resolved":{"chain":[],"catalog_revision":"r","price_revision":"p"},"attempts":[]}
		}`, &event)
		if event.Type != gearbox.WebhookEventType("future.event") {
			t.Fatalf("type = %q", event.Type)
		}
	})
}

func TestOpenEnumHelpers(t *testing.T) {
	if gearbox.CallState("future_state").Known() {
		t.Fatal("an unknown state is Known")
	}
	if !gearbox.CallStateSucceeded.Known() {
		t.Fatal("a defined state is not Known")
	}
	if got := gearbox.CallState("future_state").String(); got != "future_state" {
		t.Fatalf("String() = %q", got)
	}
	if !gearbox.CallStateSucceeded.Terminal() || !gearbox.CallStateFailed.Terminal() || !gearbox.CallStateCancelled.Terminal() {
		t.Fatal("a terminal state is not Terminal")
	}
	if gearbox.CallStateRunning.Terminal() || gearbox.CallState("future_state").Terminal() {
		t.Fatal("a non-terminal state is Terminal")
	}
	if !gearbox.AttemptPurposeInitial.Known() || gearbox.AttemptPurpose("future").Known() {
		t.Fatal("AttemptPurpose.Known() disagrees with the contract")
	}
	if !gearbox.MediaSourceTypeBase64.Known() || gearbox.MediaSourceType("future").Known() {
		t.Fatal("MediaSourceType.Known() disagrees with the contract")
	}
	if gearbox.MediaSourceTypeS3.String() != "s3" {
		t.Fatal("MediaSourceType.String() changed the value")
	}
	if gearbox.WebhookEventTypeCallSucceeded.String() != "call.succeeded" {
		t.Fatal("WebhookEventType.String() changed the value")
	}
	if reason, ok := gearbox.AttemptCostFlag("cost_unpriced:no_usage").Unpriced(); !ok || reason != "no_usage" {
		t.Fatalf("AttemptCostFlag.Unpriced() = (%q, %v)", reason, ok)
	}
}

func mustDecode(t *testing.T, input string, dst any) {
	t.Helper()
	if err := json.Unmarshal([]byte(input), dst); err != nil {
		t.Fatalf("decode: %v", err)
	}
}
