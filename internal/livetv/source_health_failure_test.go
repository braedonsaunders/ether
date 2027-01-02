package livetv

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func TestSourceKeepsItsPlaceAfterServerFailures(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	s := &Service{o: Options{Now: func() time.Time { return now }}}
	s.history.s = s
	primary := StreamSource{ID: "primary", URL: "https://provider.example/main", Enabled: true}
	backup := StreamSource{ID: "backup", URL: "https://provider.example/backup", Enabled: true, Priority: 1}
	for _, row := range []struct {
		label string
		err   error
	}{
		{"cancelled by Ether", context.Canceled},
		{"video conversion disabled", core.ErrVideoTranscodingDisabled},
		{"encoder capacity", transcode.ErrEncoderCapacity},
		{"converter output failed", transcode.ErrStartupOutput},
		{"converter not installed", &exec.Error{Name: "ffmpeg", Err: exec.ErrNotFound}},
		{"disk full", &os.PathError{Op: "write", Path: "playlist", Err: syscall.ENOSPC}},
		{"worker unavailable", WorkerUnavailable()},
	} {
		t.Run(row.label, func(t *testing.T) {
			ch := Channel{ID: row.label, OwnerStreamSources: true, StreamSources: []StreamSource{primary, backup}}
			s.recordSourceHealth(ch.ID, primary, nil, true)
			s.recordSourceHealth(ch.ID, primary, fmt.Errorf("live startup: %w", row.err), false)
			state := s.sourceStatus(ch.ID, primary)
			if got := s.orderedSourceCandidates(ch); len(got) != 2 || got[0].ID != primary.ID || state.Failures != 0 || !state.RetryAfter.IsZero() {
				t.Fatalf("healthy input lost its place after Ether failed: failures=%d cooldown=%v candidates=%v", state.Failures, state.RetryAfter, sourceIDs(got))
			}
		})
	}
	ch := Channel{ID: "provider refused", OwnerStreamSources: true, StreamSources: []StreamSource{primary, backup}}
	s.recordSourceHealth(ch.ID, primary, providerResponseError(http.StatusServiceUnavailable), false)
	if got := s.orderedSourceCandidates(ch); len(got) != 2 || got[0].ID != backup.ID {
		t.Fatalf("a provider failure should still put its backup first: %v", sourceIDs(got))
	}
}
