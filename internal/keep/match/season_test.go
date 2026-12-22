package match

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/vault"
)

// A pack picked from a season's list is looked for by the season search in
// every pass, because the search for its one episode never lists it. A server
// that does not know the mark ends that one pick and sends nothing.
func TestPickFromSeason(t *testing.T) {
	for _, tc := range []struct {
		name           string
		season, knows  bool
		addsOff        bool // for the first pass
		want           string
		sends          int
		title, seasons int  // searches
		pending        bool // the add's item is not finished yet
		missing        bool // the source does not have the release
		answer         error
	}{
		{name: "from a season's list", season: true, knows: true, want: "done ", sends: 1, seasons: 1},
		{name: "after a wait", season: true, knows: true, addsOff: true, want: "done ", sends: 1, seasons: 2},
		{name: "while its add is open", season: true, knows: true, pending: true, want: "waiting downloading", sends: 1, seasons: 1},
		{name: "not there any more", season: true, knows: true, missing: true, want: "failed exhausted", seasons: 1},
		{name: "no answer", season: true, knows: true, missing: true, answer: core.ErrSourceUnavailable, want: "waiting waiting", seasons: 1},
		{name: "from the title's list", knows: true, want: "failed exhausted", title: 1},
		{name: "a server without the search", season: true, want: "failed exhausted", title: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			rows, picked := pickRows()
			pick := pickOf(picked)
			pick.Season = tc.season
			if tc.missing {
				rows = nil
			}
			j.Reason, j.ResumeRelease = keep.ReasonPicked, pick.encode()
			j = must(s.Store.UpdateJob(ctx, j))
			title, seasons, sends := 0, 0, 0
			s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) { title++; return rows[5:], nil }
			if tc.knows {
				s.SearchSeason = func(_ context.Context, _ *core.Title, _, source string) ([]core.Release, error) {
					if source != picked.IndexerID {
						t.Errorf("asked %q for a pick of %q", source, picked.IndexerID)
					}
					seasons++
					return rows, tc.answer
				}
			}
			off := tc.addsOff
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				if off {
					return debrid.KeepReceipt{}, debrid.ErrKeepAddsOff
				}
				if q.Release.ID != picked.ID || q.Release.TorrentInfoHash() != picked.TorrentInfoHash() {
					t.Fatalf("added another release %+v", q.Release)
				}
				check(t, authorize(ctx, id, q))
				sends++
				outcome := debrid.KeepReady
				if tc.pending {
					outcome = debrid.KeepPending
				}
				return debrid.KeepReceipt{Sent: true, Outcome: outcome, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
			}
			j = finish(t, s, j, s.NewPass().Run(ctx, j))
			if off {
				if p, _ := keep.ParsePick(j.ResumeRelease); !p.Season || j.Status != keep.JobParked {
					t.Fatalf("the wait lost the mark: %+v", j)
				}
				off = false
				j = leaseJob(t, s, j)
				j = finish(t, s, j, s.NewPass().Run(ctx, j))
			}
			if got := fmt.Sprint(j.Status, " ", j.Outcome); got != tc.want || sends != tc.sends || title != tc.title || seasons != tc.seasons {
				t.Errorf("%q, %d sends, %d title and %d season searches; want %+v", got, sends, title, seasons, tc)
			}
			if p, _ := keep.ParsePick(j.ResumeRelease); tc.pending && !p.Season {
				t.Errorf("the open add lost the mark: %s", j.ResumeRelease)
			}
		})
	}
}

// Which episodes a stored file list proves, and that no stored list proves
// nothing.
func TestPackEpisodes(t *testing.T) {
	s, _ := fixture(t)
	ctx := t.Context()
	put := func(hash, name string, private bool, files ...string) {
		t.Helper()
		var list []vault.TorrentFile
		for _, f := range files {
			list = append(list, vault.TorrentFile{Path: f, Size: 700 << 20})
		}
		must(s.Vault.Put(ctx, vault.PutRequest{Release: core.Release{Name: name, InfoHash: hash, Protocol: core.ProtocolTorrent}, Private: private,
			Torrent: &vault.Torrent{InfoHash: hash, Files: list}}))
	}
	const name = "Signal.S01.1080p.WEB-DL.H264-GRP"
	put(rankedHash(21), name, false, "Signal.S01/Signal.S01E01.mkv", "Signal.S01/Signal.S01E02.mkv", "Signal.S01/Harbour.S01E03.mkv", "Signal.S01/04 - Tide.mkv")
	put(rankedHash(22), name, false)
	titles := []*core.Title{epTitle(core.EpisodeKey(2, 1, 1)), epTitle(core.EpisodeKey(2, 1, 2)), epTitle(core.EpisodeKey(2, 1, 3)), epTitle(core.EpisodeKey(2, 1, 4)), epTitle(core.EpisodeKey(2, 1, 5))}
	for _, tc := range []struct {
		name, hash string
		want       []bool
		known      bool
	}{
		// Another show's file and one without a season prove nothing.
		{"stored", rankedHash(21), []bool{true, true, false, false, false}, true},
		{"no files", rankedHash(22), nil, false},
		{"never seen", rankedHash(23), nil, false},
		{"no hash", "", nil, false},
	} {
		has, known, err := PackEpisodes(s.Vault)(ctx, core.Release{Name: name, InfoHash: tc.hash, Protocol: core.ProtocolTorrent}, titles)
		if err != nil || known != tc.known || !slices.Equal(has, tc.want) {
			t.Errorf("%s: %v %v %v", tc.name, has, known, err)
		}
	}
}
