package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/braedonsaunders/ether/internal/operatorpolicy"
)

// Thumbnails around where you are come every 10 seconds where nobody has
// chosen anything. Off is a choice, and stays one wherever settings travel.
func TestSeekPreviewsNearbyKeepsOff(t *testing.T) {
	file := func(t *testing.T, dir, doc string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name, doc string
		want      int
	}{
		{"new server", "", 10},
		{"settings from before", `{"transcode":{"seekPreviews":true}}`, 10},
		{"settings without the section", `{"server":{"port":1234}}`, 10},
		{"off", `{"transcode":{"seekPreviewsNearby":0}}`, 0},
		{"every minute", `{"transcode":{"seekPreviewsNearby":60}}`, 60},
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
			if got := s.Read().Transcode.SeekPreviewsNearby; got != c.want {
				t.Errorf("%d, want %d", got, c.want)
			}
			// Another change writes the whole file.
			if err := s.Update(func(c *Config) error { c.Server.AllowRemoteConsole = true; return nil }); err != nil {
				t.Fatal(err)
			}
			s.Close()
			again, err := Read(dir)
			if err != nil || again.Transcode.SeekPreviewsNearby != c.want {
				t.Errorf("after a save: %d, %v, want %d", again.Transcode.SeekPreviewsNearby, err, c.want)
			}
		})
	}

	t.Run("restored from a backup", func(t *testing.T) {
		for doc, want := range map[string]int{
			`{"server":{"port":1234},"transcode":{"seekPreviewsNearby":0}}`: 0,
			`{"server":{"port":1234},"transcode":{}}`:                       10,
		} {
			staged := t.TempDir()
			file(t, staged, doc)
			if err := PrepareRestoreSettings(staged, t.TempDir(), Server{Port: 1}); err != nil {
				t.Fatal(err)
			}
			got, err := Read(staged)
			if err != nil || got.Transcode.SeekPreviewsNearby != want {
				t.Errorf("%s: %d, %v, want %d", doc, got.Transcode.SeekPreviewsNearby, err, want)
			}
		}
	})

	t.Run("mounted settings file", func(t *testing.T) {
		policy := filepath.Join(t.TempDir(), "policy.json")
		if err := os.WriteFile(policy, []byte(`{"lock":{"transcode.seekPreviewsNearby":0}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		file(t, dir, `{"transcode":{"seekPreviewsNearby":30}}`)
		t.Setenv(operatorpolicy.FileEnv, policy)
		got, err := Read(dir)
		if err != nil || got.Transcode.SeekPreviewsNearby != 0 {
			t.Errorf("%d, %v, want off", got.Transcode.SeekPreviewsNearby, err)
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
		if _, there := transcode["seekPreviewsNearby"]; there || shared["server"] == nil {
			t.Error("one server's choice goes to the others")
		}
		local := Defaults("")
		local.Transcode.SeekPreviewsNearby = 0
		got, err := MergeShared(local, SharedJSON(others))
		if err != nil || got.Transcode.SeekPreviewsNearby != 0 {
			t.Errorf("%d, %v, want off", got.Transcode.SeekPreviewsNearby, err)
		}
	})
}
