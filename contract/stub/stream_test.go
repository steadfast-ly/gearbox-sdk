package main

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSplitFragmentsKeepsRunesWhole(t *testing.T) {
	input := `{"name":"日本語"}`
	fragments := splitFragments(input)
	if len(fragments) < 2 {
		t.Fatalf("fragments = %q, want at least two", fragments)
	}
	for _, fragment := range fragments {
		if !utf8.ValidString(fragment) {
			t.Errorf("fragment %q is not valid UTF-8", fragment)
		}
	}
	if got := strings.Join(fragments, ""); got != input {
		t.Errorf("joined fragments = %q, want %q", got, input)
	}
}
