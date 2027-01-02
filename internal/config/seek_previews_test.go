package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/braedonsaunders/ether/internal/operatorpolicy"
)

// Thumbnails are made ahead of time where nobody has chosen anything. Off is a
// choice, and stays one wherever settings travel.
func TestSeekPreviewsAheadKeepsOff(t *testing.T) {
	file := func(t *testing.T, dir, doc string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name, doc string
		want      bool
	}{
		{"new server", "", true},
		{"settings from before", `{"transcode":{"seekPreviews":true}}`, true},
		{"settings without the section", `{"server":{"port":1234}}`, true},
		{"off", `{"transcode":{"seekPreviewsAhead":false}}`, false},
		{"on", `{"transcode":{"seekPreviewsAhead":true}}`, true},
		{"a key that Ether does not know", `{"transcode":{"seekPreviewsNearby":0}}`, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			if c.doc != "" {
				file(t, dir, c.doc)
			}
			s, err := Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			if got := s.Read().Transcode.SeekPreviewsAhead; got != c.want {
				t.Errorf("%v, want %v", got, c.want)
			}
			// Another change writes the whole file.
			if err := s.Update(func(c *Config) error { c.Server.AllowRemoteConsole = true; return nil }); err != nil {
				t.Fatal(err)
			}
			s.Close()
			again, err := Read(dir)
			if err != nil || again.Transcode.SeekPreviewsAhead != c.want {
				t.Errorf("after a save: %v, %v, want %v", again.Transcode.SeekPreviewsAhead, err, c.want)
			}
		})
	}

	t.Run("restored from a backup", func(t *testing.T) {
		for doc, want := range map[string]bool{
			`{"server":{"port":1234},"transcode":{"seekPreviewsAhead":false}}`: false,
			`{"server":{"port":1234},"transcode":{}}`:                          true,
		} {
			staged := t.TempDir()
			file(t, staged, doc)
			if err := PrepareRestoreSettings(staged, t.TempDir(), Server{Port: 1}); err != nil {
				t.Fatal(err)
			}
			got, err := Read(staged)
			if err != nil || got.Transcode.SeekPreviewsAhead != want {
				t.Errorf("%s: %v, %v, want %v", doc, got.Transcode.SeekPreviewsAhead, err, want)
			}
		}
	})

	t.Run("mounted settings file", func(t *testing.T) {
		policy := filepath.Join(t.TempDir(), "policy.json")
		if err := os.WriteFile(policy, []byte(`{"lock":{"transcode.seekPreviewsAhead":false}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		file(t, dir, `{"transcode":{"seekPreviewsAhead":true}}`)
		t.Setenv(operatorpolicy.FileEnv, policy)
		got, err := Read(dir)
		if err != nil || got.Transcode.SeekPreviewsAhead {
			t.Errorf("%v, %v, want off", got.Transcode.SeekPreviewsAhead, err)
		}
	})

	// The variable for all seek previews says nothing about this switch.
	t.Run("variable for seek previews", func(t *testing.T) {
		dir := t.TempDir()
		file(t, dir, `{"transcode":{"seekPreviews":false,"seekPreviewsAhead":false}}`)
		t.Setenv("ETHER_SEEK_PREVIEWS", "on")
		got, err := Read(dir)
		if err != nil || !got.Transcode.SeekPreviews || got.Transcode.SeekPreviewsAhead {
			t.Errorf("previews %v, ahead of time %v, %v, want on and off", got.Transcode.SeekPreviews, got.Transcode.SeekPreviewsAhead, err)
		}
	})

	// Each server has its own choice, and hears nothing of the others'. So a
	// server that does not know the setting cannot lose it for them either.
	t.Run("shared settings", func(t *testing.T) {
		others := Defaults("")
		var shared map[string]any
		if err := json.Unmarshal(SharedJSON(others), &shared); err != nil {
			t.Fatal(err)
		}
		transcode, _ := shared["transcode"].(map[string]any)
		if _, there := transcode["seekPreviewsAhead"]; there || shared["server"] == nil {
			t.Error("one server's choice goes to the others")
		}
		local := Defaults("")
		local.Transcode.SeekPreviewsAhead = false
		got, err := MergeShared(local, SharedJSON(others))
		if err != nil || got.Transcode.SeekPreviewsAhead {
			t.Errorf("%v, %v, want off", got.Transcode.SeekPreviewsAhead, err)
		}
	})
}
