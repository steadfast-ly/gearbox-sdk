package gen

import "strings"

// OpenEnums names the open enum types this file gives Known and String. The
// specprep test asserts the contract's named set equals this list, so a new
// enum fails CI until its helpers are added.
var OpenEnums = []string{
	"AttemptCostFlag",
	"AttemptCredentialSource",
	"AttemptOutcome",
	"AttemptPurpose",
	"AttemptState",
	"CallDelivery",
	"CallFlag",
	"CallState",
	"CallStopReason",
	"ContentReadPart",
	"ContentReadRole",
	"ContentReadSource",
	"DroppedBlockKind",
	"MediaSourceType",
	"ResponseBlockType",
	"RungValidityMode",
	"RungValidityUsedMode",
	"StreamBlockDeltaEventDeltaType",
	"StreamBlockStartEventBlockType",
	"StreamGapEventReason",
	"WebhookEventType",
}

// An open enum may gain values: a value this client does not know is kept and
// passed through (decoded from a response, sent in a request). These helpers
// make the generated type usable without closing it; `Known` is `Valid` under
// the name the contract uses and `String` makes the value printable.

// Known reports whether the value is one the contract defines.
func (e AttemptCostFlag) Known() bool { return e.Valid() }

// String returns the value unchanged.
func (e AttemptCostFlag) String() string { return string(e) }

// Unpriced reports whether the flag marks an estimated charge and returns the
// reason after `cost_unpriced:`, or "" for a bare `cost_unpriced`.
func (e AttemptCostFlag) Unpriced() (reason string, ok bool) {
	value := string(e)
	if value == "cost_unpriced" {
		return "", true
	}
	if reason, found := strings.CutPrefix(value, "cost_unpriced:"); found {
		return reason, true
	}
	return "", false
}

// Known reports whether the value is one the contract defines.
func (e AttemptCredentialSource) Known() bool { return e.Valid() }

// String returns the value unchanged.
func (e AttemptCredentialSource) String() string { return string(e) }

// Known reports whether the value is one the contract defines.
func (e AttemptOutcome) Known() bool { return e.Valid() }

// String returns the value unchanged.
func (e AttemptOutcome) String() string { return string(e) }

// Known reports whether the value is one the contract defines.
func (e AttemptPurpose) Known() bool { return e.Valid() }

// String returns the value unchanged.
func (e AttemptPurpose) String() string { return string(e) }

// Known reports whether the value is one the contract defines.
func (e AttemptState) Known() bool { return e.Valid() }

// String returns the value unchanged.
func (e AttemptState) String() string { return string(e) }

// Known reports whether the value is one the contract defines.
func (e CallDelivery) Known() bool { return e.Valid() }

// String returns the value unchanged.
func (e CallDelivery) String() string { return string(e) }

// Known reports whether the value is one the contract defines.
func (e CallFlag) Known() bool { return e.Valid() }

// String returns the value unchanged.
func (e CallFlag) String() string { return string(e) }

// Known reports whether the value is one the contract defines.
func (e CallState) Known() bool { return e.Valid() }

// String returns the value unchanged.
func (e CallState) String() string { return string(e) }

// Terminal reports whether the state is one of the contract's terminal states.
// An unknown state is not terminal, so a wait keeps polling it.
func (e CallState) Terminal() bool {
	switch e {
	case CallStateSucceeded, CallStateFailed, CallStateCancelled:
		return true
	}
	return false
}

// Known reports whether the value is one the contract defines.
func (e CallStopReason) Known() bool { return e.Valid() }

// String returns the value unchanged.
func (e CallStopReason) String() string { return string(e) }

// Known reports whether the value is one the contract defines.
func (e ContentReadPart) Known() bool { return e.Valid() }

// String returns the value unchanged.
func (e ContentReadPart) String() string { return string(e) }

// Known reports whether the value is one the contract defines.
func (e ContentReadRole) Known() bool { return e.Valid() }

// String returns the value unchanged.
func (e ContentReadRole) String() string { return string(e) }

// Known reports whether the value is one the contract defines.
func (e ContentReadSource) Known() bool { return e.Valid() }

// String returns the value unchanged.
func (e ContentReadSource) String() string { return string(e) }

// Known reports whether the value is one the contract defines.
func (e DroppedBlockKind) Known() bool { return e.Valid() }

// String returns the value unchanged.
func (e DroppedBlockKind) String() string { return string(e) }

// Known reports whether the value is one the contract defines.
func (e MediaSourceType) Known() bool { return e.Valid() }

// String returns the value unchanged.
func (e MediaSourceType) String() string { return string(e) }

// Known reports whether the value is one the contract defines.
func (e ResponseBlockType) Known() bool { return e.Valid() }

// String returns the value unchanged.
func (e ResponseBlockType) String() string { return string(e) }

// Known reports whether the value is one the contract defines.
func (e RungValidityMode) Known() bool { return e.Valid() }

// String returns the value unchanged.
func (e RungValidityMode) String() string { return string(e) }

// Known reports whether the value is one the contract defines.
func (e RungValidityUsedMode) Known() bool { return e.Valid() }

// String returns the value unchanged.
func (e RungValidityUsedMode) String() string { return string(e) }

// Known reports whether the value is one the contract defines.
func (e StreamBlockDeltaEventDeltaType) Known() bool { return e.Valid() }

// String returns the value unchanged.
func (e StreamBlockDeltaEventDeltaType) String() string { return string(e) }

// Known reports whether the value is one the contract defines.
func (e StreamBlockStartEventBlockType) Known() bool { return e.Valid() }

// String returns the value unchanged.
func (e StreamBlockStartEventBlockType) String() string { return string(e) }

// Known reports whether the value is one the contract defines.
func (e StreamGapEventReason) Known() bool { return e.Valid() }

// String returns the value unchanged.
func (e StreamGapEventReason) String() string { return string(e) }

// Known reports whether the value is one the contract defines.
func (e WebhookEventType) Known() bool { return e.Valid() }

// String returns the value unchanged.
func (e WebhookEventType) String() string { return string(e) }
