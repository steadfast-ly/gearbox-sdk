package gearbox

import (
	"encoding/json"
	"testing"
)

func TestUnionConstructors(t *testing.T) {
	tests := []struct {
		name  string
		value any
		want  string
	}{
		{"alias", Alias("claude"), `{"alias":"claude"}`},
		{"selector", Selector("claude", SelectorVersion("2026-01-01"), SelectorProvider("anthropic")), `{"family":"claude","provider":"anthropic","version":"2026-01-01"}`},
		{"selector without optional fields", Selector("claude"), `{"family":"claude"}`},
		{"selector ignores empty options", Selector("claude", SelectorVersion(""), SelectorProvider("")), `{"family":"claude"}`},
		{"deployment", Deployment("anthropic-prod"), `{"deployment":"anthropic-prod"}`},
		{"thinking budget", ThinkingBudget(1024), `{"budget_tokens":1024}`},
		{"thinking effort", ThinkingEffort(CallRequestThinkingEffortValueHigh), `{"effort":"high"}`},
		{"tool choice mode", ToolChoiceMode(CallRequestToolChoiceModeAuto), `"auto"`},
		{"tool choice name", ToolChoiceName("lookup"), `{"name":"lookup"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := json.Marshal(tt.value)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tt.want {
				t.Fatalf("JSON = %s, want %s", got, tt.want)
			}
		})
	}
}
