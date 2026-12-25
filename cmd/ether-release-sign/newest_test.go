package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestNewestKeepsAMovingTagFromGoingBack(t *testing.T) {
	for _, c := range []struct {
		version, stable, beta string
		want                  bool
	}{
		{"0.4.2", "0.4.1", "0.4.2-beta.11", true}, // the stable release of the betas before it
		{"0.4.2", "0.4.1", "0.5.0-beta.1", false}, // the next betas are out already
		{"0.4.3", "0.4.2", "0.5.0-beta.3", false}, // a hotfix beside them
		{"0.5.0-beta.1", "0.4.2", "0.4.2-beta.11", true},
		{"0.5.0-beta.10", "0.4.3", "0.5.0-beta.9", true},
		{"0.4.2-beta.12", "0.4.2", "0.4.2-beta.11", false},
		{"0.5.0", "0.4.3", "0.5.0-beta.10", true},
		{"0.5.0-beta.1", "0.4.2", "0.5.0-beta.1", true}, // the job runs again
	} {
		dir := t.TempDir()
		var paths []string
		for channel, version := range map[string]string{"stable": c.stable, "beta": c.beta} {
			path := filepath.Join(dir, channel+".json")
			if err := os.WriteFile(path, fmt.Appendf(nil, `{"version":%q,"channel":%q}`, version, channel), 0o600); err != nil {
				t.Fatal(err)
			}
			paths = append(paths, path)
		}
		if got, err := isNewest(c.version, paths); err != nil || got != c.want {
			t.Errorf("%s beside stable %s and beta %s: %v, %v, want %v", c.version, c.stable, c.beta, got, err, c.want)
		}
	}
	if got, err := isNewest("0.5.0-beta.1", nil); err != nil || !got {
		t.Errorf("the first release of all: %v, %v", got, err)
	}
	broken := filepath.Join(t.TempDir(), "beta.json")
	if err := os.WriteFile(broken, []byte(`{"channel":"beta"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := isNewest("0.4.2", []string{broken}); err == nil {
		t.Error("a manifest without a version was accepted")
	}
	if _, err := isNewest("", nil); err == nil {
		t.Error("no version was accepted")
	}
}
