package problems

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// startAfter leaves the marker of an earlier run behind, starts Ether on it,
// and returns the one problem that start reported.
func startAfter(t *testing.T, version string, previous runMarker) Problem {
	t.Helper()
	path := filepath.Join(t.TempDir(), "problems.running")
	s, c := newTestService(t, Options{RunMarker: path, Version: version})
	if previous.Boot == "" {
		if previous.Boot = hostBootID(t.Context()); previous.Boot == "" {
			t.Skip("no host boot identity here")
		}
	}
	previous.Started = c.t.Add(-time.Hour)
	if !previous.Stopping.IsZero() {
		previous.Stopping = c.t.Add(-10 * time.Second)
	}
	data, err := json.Marshal(previous)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	s.startRunMarker(t.Context())
	page, err := s.List(t.Context(), Query{})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("want one problem, got %+v, err=%v", page, err)
	}
	p, err := s.Get(t.Context(), page.Items[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	return *p
}

func TestUncleanStopIsOnlyACrashWithoutAStopRequest(t *testing.T) {
	asked := time.Unix(1, 0)
	for name, tc := range map[string]struct {
		previous      runMarker
		typ, severity string
		headline      string
		summary       string
	}{
		"killed while running":                       {runMarker{Version: "1.0.0"}, TypeServerCrashed, Critical, "Ether stopped unexpectedly", ""},
		"killed while running, then updated":         {runMarker{Version: "0.9.0"}, TypeServerCrashed, Critical, "Ether stopped unexpectedly", ""},
		"marker from before stop requests were kept": {runMarker{}, TypeServerCrashed, Critical, "Ether stopped unexpectedly", ""},
		"host went down while running":               {runMarker{Boot: "another-boot", Version: "1.0.0"}, TypeHostRestarted, Warning, "The computer Ether runs on restarted unexpectedly", ""},
		"stop cut short":                             {runMarker{Version: "1.0.0", Stopping: asked}, TypeForcedStop, Info, "Ether was stopped before it finished closing", "It didn't crash"},
		"stop cut short by an update":                {runMarker{Version: "0.9.0", Stopping: asked}, TypeForcedStop, Info, "Ether was stopped before it finished closing for an update", "0.9.0 to 1.0.0"},
		"stop cut short by the host restarting":      {runMarker{Boot: "another-boot", Version: "1.0.0", Stopping: asked}, TypeForcedStop, Info, "The computer restarted before Ether finished closing", "It didn't crash"},
	} {
		t.Run(name, func(t *testing.T) {
			p := startAfter(t, "1.0.0", tc.previous)
			if p.Type != tc.typ || p.Severity != tc.severity || p.Headline != tc.headline || !strings.Contains(p.SummaryText, tc.summary) {
				t.Fatalf("got %s (%s) %q: %q", p.Type, p.Severity, p.Headline, p.SummaryText)
			}
		})
	}
}

func TestStopRequestIsKeptWithThePlaysItInterrupts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "problems.running")
	playing := []InterruptedPlay{{ID: "play-1"}}
	s, _ := newTestService(t, Options{RunMarker: path, Version: "1.0.0", ActivePlays: func() []InterruptedPlay { return playing }})
	read := func() (m runMarker) {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil || json.Unmarshal(data, &m) != nil {
			t.Fatalf("marker %q, err=%v", data, err)
		}
		return m
	}
	s.startRunMarker(t.Context())
	if m := read(); !m.Stopping.IsZero() || m.Version != "1.0.0" {
		t.Fatalf("running marker %+v", m)
	}
	s.StopRequested()
	// Shutdown ends the plays; the periodic refresh mustn't forget them.
	playing = nil
	s.saveRunMarker()
	if m := read(); m.Stopping.IsZero() || len(m.Plays) != 1 {
		t.Fatalf("stopping marker %+v", m)
	}
}

func TestStopRequestedBeforeTheStartCheckIsKept(t *testing.T) {
	path := filepath.Join(t.TempDir(), "problems.running")
	s, _ := newTestService(t, Options{RunMarker: path})
	s.StopRequested()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the previous run's marker must be left for the start check, err=%v", err)
	}
	s.startRunMarker(t.Context())
	if s.marker.Stopping.IsZero() {
		t.Fatal("stop request lost")
	}
}

func TestCleanStopLeavesNoMarker(t *testing.T) {
	path := filepath.Join(t.TempDir(), "problems.running")
	s, _ := newTestService(t, Options{RunMarker: path})
	s.Start()
	s.StopRequested()
	s.Close()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("marker left after a clean stop, err=%v", err)
	}
}
