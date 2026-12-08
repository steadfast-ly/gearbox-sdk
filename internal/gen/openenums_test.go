package gen

import "testing"

func TestOpenEnumsHaveHelpers(t *testing.T) {
	enums := map[string]any{
		"AttemptCredentialSource": AttemptCredentialSource(""),
		"AttemptOutcome":          AttemptOutcome(""),
		"AttemptPurpose":          AttemptPurpose(""),
		"AttemptState":            AttemptState(""),
		"CallFlag":                CallFlag(""),
		"CallState":               CallState(""),
		"CallStopReason":          CallStopReason(""),
		"ContentReadPart":         ContentReadPart(""),
		"ContentReadRole":         ContentReadRole(""),
		"ContentReadSource":       ContentReadSource(""),
		"DroppedBlockKind":        DroppedBlockKind(""),
		"ResponseBlockType":       ResponseBlockType(""),
		"RungValidityMode":        RungValidityMode(""),
		"RungValidityUsedMode":    RungValidityUsedMode(""),
		"WebhookEventType":        WebhookEventType(""),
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
