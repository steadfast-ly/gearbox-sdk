package gen

import "testing"

func TestAttemptCostFlagUnpriced(t *testing.T) {
	tests := []struct {
		flag   AttemptCostFlag
		reason string
		ok     bool
	}{
		{AttemptCostFlagCostUnpriced, "", true},
		{AttemptCostFlagCostUnpricedNoUsage, "no_usage", true},
		{AttemptCostFlagCostUnpricedNoTier, "no_tier", true},
		{AttemptCostFlagCostUnpricedUnplaceableUsage, "unplaceable_usage", true},
		{AttemptCostFlag("cost_unpriced:new_reason"), "new_reason", true},
		{AttemptCostFlagCostDivergence, "", false},
		{AttemptCostFlagCostOverReservation, "", false},
		{AttemptCostFlagCostUnbilled, "", false},
	}
	for _, tt := range tests {
		reason, ok := tt.flag.Unpriced()
		if reason != tt.reason || ok != tt.ok {
			t.Errorf("%q.Unpriced() = (%q, %v), want (%q, %v)", tt.flag, reason, ok, tt.reason, tt.ok)
		}
	}
}

func TestOpenEnumsHaveHelpers(t *testing.T) {
	enums := map[string]any{
		"AttemptCostFlag":                AttemptCostFlag(""),
		"AttemptCredentialSource":        AttemptCredentialSource(""),
		"AttemptOutcome":                 AttemptOutcome(""),
		"AttemptPurpose":                 AttemptPurpose(""),
		"AttemptState":                   AttemptState(""),
		"CallDelivery":                   CallDelivery(""),
		"CallFlag":                       CallFlag(""),
		"CallState":                      CallState(""),
		"CallStopReason":                 CallStopReason(""),
		"ContentReadPart":                ContentReadPart(""),
		"ContentReadRole":                ContentReadRole(""),
		"ContentReadSource":              ContentReadSource(""),
		"DroppedBlockKind":               DroppedBlockKind(""),
		"MediaSourceType":                MediaSourceType(""),
		"ResponseBlockType":              ResponseBlockType(""),
		"RungValidityMode":               RungValidityMode(""),
		"RungValidityUsedMode":           RungValidityUsedMode(""),
		"StreamBlockDeltaEventDeltaType": StreamBlockDeltaEventDeltaType(""),
		"StreamBlockStartEventBlockType": StreamBlockStartEventBlockType(""),
		"StreamGapEventReason":           StreamGapEventReason(""),
		"WebhookEventType":               WebhookEventType(""),
	}
	if len(enums) != len(OpenEnums) {
		t.Fatalf("OpenEnums lists %d types, the helper test covers %d", len(OpenEnums), len(enums))
	}
	for _, name := range OpenEnums {
		value, ok := enums[name]
		if !ok {
			t.Fatalf("OpenEnums lists %s but the helper test has no value for it", name)
		}
		if _, ok := value.(interface {
			Known() bool
			String() string
		}); !ok {
			t.Fatalf("%s lacks Known/String", name)
		}
	}
}
