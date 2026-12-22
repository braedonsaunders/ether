package debrid

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A download permission withdrawn, or the content seen private, while a Keep
// add is authorized or its claim written is seen by the last check: nothing
// is sent, on every provider. An add of cached content needs no download
// permission; a private copy seen meanwhile still stops it, because the
// request was built for a public one.
func TestKeepAddPermissionAtLastCheck(t *testing.T) {
	for _, kind := range lifecycleKinds {
		for _, during := range []string{"authorization", "the claim write"} {
			for _, tc := range []struct {
				name                 string
				cachedOnly, off, saw bool
				sent                 bool
			}{
				{name: "nothing changed", sent: true},
				{name: "downloads off", off: true},
				{name: "seen private", saw: true},
				{name: "cached only, downloads off", cachedOnly: true, off: true, sent: true},
				{name: "cached only, seen private", cachedOnly: true, saw: true},
			} {
				if kind == "premiumize" && tc.cachedOnly {
					continue // cached content is served there without an add
				}
				t.Run(kind+"/"+during+"/"+tc.name, func(t *testing.T) {
					t.Cleanup(core.ForgetPrivateHashes)
					state := "ready"
					if kind == "premiumize" {
						state = "pending" // ready content is served without an add too
					}
					f := newLifecycle(t, kind, state)
					f.cached.Store(tc.cachedOnly)
					s := keepAll(f.service(store.OpenTest(t), nil))
					setRemoval(s, true) // a cached-only add with a file selection needs it
					allowed := true
					change := func() {
						allowed = !tc.off
						if tc.saw {
							core.NotePrivateHashes(context.Background(), []string{testHash})
						}
					}
					var auth keepAuth
					if during == "authorization" {
						auth.onAdd = change
					} else {
						s.keepBeforeSend = change
					}
					req := auth.req(KeepAdd{Purpose: KeepPurposeNew, Release: core.Release{Protocol: core.ProtocolTorrent, InfoHash: testHash, Name: "Film"}, Download: !tc.cachedOnly})
					req.AllowDownload = func() bool { return allowed }
					r, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, req)
					if n, _ := auth.counts(); n != 1 {
						t.Fatalf("authorized %d times: %v", n, err)
					}
					if r.Sent != tc.sent || (f.adds.Load() != 0) != tc.sent || !tc.sent && (r.Outcome != KeepUnsent || !errors.Is(err, errKeepDownloadOff) || KeepPreSendOf(err) != KeepPreSendAbort) {
						t.Fatalf("receipt %+v, %d adds, %v", r, f.adds.Load(), err)
					}
				})
			}
		}
	}
}

// The same check stands before a file selection of the add: withdrawn after
// the item was made, the selection is not sent and waits for the permission.
func TestKeepSelectionPermissionAtLastCheck(t *testing.T) {
	for name, stop := range map[string]string{"downloads off": "download permission unavailable", "seen private": "a private item on the account waits for a file selection"} {
		t.Run(name, func(t *testing.T) {
			t.Cleanup(core.ForgetPrivateHashes)
			a := newRDSelect(t, false, false, "/Show.S01E01.mkv", "/Show.S01E02.mkv")
			s := keepAll(a.f.service(nil, nil))
			allowed := true
			req := keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepEpisode(), Download: true, AllowDownload: func() bool { return allowed }})
			req.AuthorizeSelect = func(context.Context, KeepSelection) error {
				if name == "downloads off" {
					allowed = false
				} else {
					core.NotePrivateHashes(context.Background(), []string{testHash})
				}
				return nil
			}
			r, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, req)
			if !r.Sent || r.ItemID != "77" || r.SelectionStop != stop || !slices.Equal(a.selects(), nil) {
				t.Fatalf("receipt %+v, selections %v, %v", r, a.selects(), err)
			}
		})
	}
}
