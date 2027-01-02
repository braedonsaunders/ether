package config

import (
	"strings"
	"testing"
)

func TestAnnouncementLimits(t *testing.T) {
	for text, ok := range map[string]bool{
		"":                                     true,
		"Movie night is Friday at 8":           true,
		strings.Repeat("é", MaxAnnouncement):   true,
		strings.Repeat("a", MaxAnnouncement+1): false,
		"line one\nline two":                   false,
		"tab\there":                            false,
	} {
		if got := AnnouncementProblem(text) == ""; got != ok {
			t.Errorf("AnnouncementProblem(%q) ok=%v, want %v", text, got, ok)
		}
	}
	if got := PublicAnnouncement("  Back Sunday  "); got != "Back Sunday" {
		t.Errorf("PublicAnnouncement trimmed to %q", got)
	}
	if got := PublicAnnouncement("a\nb"); got != "" {
		t.Errorf("PublicAnnouncement kept an invalid note: %q", got)
	}
}
