package main

import "testing"

func TestNextTag(t *testing.T) {
	for _, tt := range []struct{ file, beta, stable, want string }{
		{"v0.4.3", "v0.4.2-beta.11", "v0.4.2", "v0.4.3-beta.1"},
		{"v0.4.3", "v0.4.3-beta.1", "v0.4.2", "v0.4.3-beta.2"},
		{"v0.4.3", "v0.4.3-beta.4", "v0.4.3", "v0.4.4-beta.1"}, // the file has not caught up
		{"v0.4.3", "v0.5.0-beta.2", "v0.4.2", "v0.5.0-beta.3"},
		{"v0.5.0", "v0.4.3-beta.9", "v0.4.3", "v0.5.0-beta.1"},
		{"v0.4.3", "", "", "v0.4.3-beta.1"},
	} {
		beta, _ := parseTag(tt.beta)
		stable, _ := parseTag(tt.stable)
		if got, err := nextTag(tt.file, beta, stable); err != nil || got != tt.want {
			t.Errorf("nextTag(%s, %q, %q) = %q, %v, want %s", tt.file, tt.beta, tt.stable, got, err, tt.want)
		}
	}
	for _, file := range []string{"", "0.4.3", "v0.4", "v0.4.3-beta.1"} {
		if got, err := nextTag(file, tag{}, tag{}); err == nil {
			t.Errorf("nextTag(%q) = %q, want an error", file, got)
		}
	}
}
