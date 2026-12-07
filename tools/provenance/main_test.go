package main

import (
	"strings"
	"testing"
)

// The date must come from the source commit, not the clock: a re-run of the
// same sync has to render the same document or the workflow never converges.
func TestRenderUsesTheGivenDate(t *testing.T) {
	for _, date := range []string{"2020-01-02", "2031-12-31"} {
		if doc := render("v1.2.3", date); !strings.Contains(doc, "| Vendored on | "+date+" |") {
			t.Fatalf("render(%q) does not record the source date", date)
		}
	}
}

func TestValidate(t *testing.T) {
	for _, tc := range []struct {
		revision, date string
		ok             bool
	}{
		{"v1.2.3", "2026-12-07", true},
		{"179237ef9f9fa990bfe7f4d76a520d06eb53383f", "2026-12-07", true},
		{"v1.2.3-rc.1", "2026-12-07", false},
		{"spec-sync/v1.2.3", "2026-12-07", false},
		{"", "2026-12-07", false},
		{"v1.2.3", "", false},
		{"v1.2.3", "2026-13-01", false},
		{"v1.2.3", "07/12/2026", false},
	} {
		if err := validate(tc.revision, tc.date); (err == nil) != tc.ok {
			t.Fatalf("validate(%q, %q) = %v, want ok=%v", tc.revision, tc.date, err, tc.ok)
		}
	}
}
