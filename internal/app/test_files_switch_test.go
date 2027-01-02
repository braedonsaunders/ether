package app

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

// The owner's test files are the whole library while they are served. A list that was left
// there with the switch off leaves everybody their own library, as before version 0.4.2.
func TestTestFilesAreServedOnlyWhenTheyAreMeantToBe(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "transcode", "testdata", "nativeprobe", "h264_opus.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "Test film (2020).mp4")
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	fromEnv, _ := json.Marshal([]string{file})
	for _, tt := range []struct {
		name   string
		on     bool
		files  []string
		env    string
		served bool
	}{
		{"off, with files", false, []string{file}, "", false},
		{"on, with files", true, []string{file}, "", true},
		{"on, without files", true, nil, "", false},
		{"off, files from the environment", false, nil, string(fromEnv), true},
		{"off, with files, others from the environment", false, []string{"/gone.mp4"}, string(fromEnv), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			cfg, err := config.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := cfg.Update(func(c *config.Config) error {
				c.Spike.Enabled, c.Spike.LocalFiles = tt.on, tt.files
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if tt.env != "" {
				t.Setenv(config.SpikeLocalFilesEnv, tt.env)
			}
			a := setupTestAppIn(t, dir, true, Options{}, nil)
			if (a.spikeLibrary != nil) != tt.served {
				t.Errorf("the test files are the library: %t, want %t", a.spikeLibrary != nil, tt.served)
			}
			if got := len(serverLibraries(a.spikeLibrary != nil)); (got == 1) != tt.served {
				t.Errorf("%d libraries", got)
			}
		})
	}
}

// Adding a file on the page turns the switch on. Nothing else does, and it can be off
// beside a list that stays.
func TestAddingATestFileTurnsThemOn(t *testing.T) {
	a := setupTestAppOwner(t)
	for _, step := range []struct {
		does, body string
		on         bool
	}{
		{"saves nothing new", `{"enabled":false,"localFiles":[]}`, false},
		{"adds a file", `{"enabled":false,"localFiles":["/a.mkv"]}`, true},
		{"turns them off", `{"enabled":false,"localFiles":["/a.mkv"]}`, false},
		{"saves that again", `{"enabled":false,"localFiles":["/a.mkv"]}`, false},
		{"adds another", `{"localFiles":["/a.mkv","/b.mkv"]}`, true},
		{"takes one away", `{"enabled":true,"localFiles":["/a.mkv"]}`, true},
		{"turns them off again", `{"enabled":false,"localFiles":["/a.mkv"]}`, false},
	} {
		if w := doAdminAPI(t, a, http.MethodPut, "/api/config/spike", step.body); w.Code/100 != 2 {
			t.Fatalf("the owner %s: %d %s", step.does, w.Code, w.Body)
		}
		if on := a.cfg.Read().Spike.Enabled; on != step.on {
			t.Errorf("the owner %s: served %t, want %t", step.does, on, step.on)
		}
	}
	// A whole document, from a backup for example, says what it means.
	whole := a.cfg.Read()
	whole.Spike.LocalFiles = append(whole.Spike.LocalFiles, "/c.mkv")
	body, err := json.Marshal(whole)
	if err != nil {
		t.Fatal(err)
	}
	if w := doAdminAPI(t, a, http.MethodPut, "/api/config", string(body)); w.Code/100 != 2 {
		t.Fatalf("whole: %d %s", w.Code, w.Body)
	}
	if spike := a.cfg.Read().Spike; spike.Enabled || len(spike.LocalFiles) != 2 {
		t.Errorf("after a whole document: %+v", spike)
	}
}
