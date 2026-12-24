package debrid

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// The account a Keep add was admitted on must still be the configured
// one when the add leaves: disabled, or given other credentials, while
// the add's authorization waited for the database, nothing is sent. The
// selection resume checks the same way.
func TestKeepAddRechecksAccountAfterAuthorize(t *testing.T) {
	for _, kind := range []string{config.DebridRealDebrid, config.DebridTorBox} {
		for _, change := range []string{"disabled", "other credentials", "unchanged"} {
			t.Run(kind+"/"+change, func(t *testing.T) {
				f := newLifecycle(t, kind, "ready")
				s := keepAll(f.service(nil, nil))
				cfg := s.Config()
				switch change {
				case "disabled":
					cfg.Providers[0].Enabled = false
				case "other credentials":
					cfg.Providers[0].APIKey = testKey + "-other"
				}
				req := keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: testHash, Name: "Film"}, Download: kind != config.DebridTorBox})
				req.Authorize = func(context.Context, KeepDispatch) error {
					if change != "unchanged" {
						s.UpdateConfig(cfg) // while the dispatch waited for its locks
						keepAll(s)
					}
					return nil
				}
				_, err := s.AcquireForKeep(t.Context(), "account", req)
				if change == "unchanged" {
					if err != nil || f.adds.Load() != 1 {
						t.Fatalf("not sent: %v, adds %d", err, f.adds.Load())
					}
					return
				}
				if !errors.Is(err, ErrKeepDenied) || f.adds.Load() != 0 {
					t.Fatalf("sent on a changed account: %v, adds %d", err, f.adds.Load())
				}
			})
		}
	}
}
