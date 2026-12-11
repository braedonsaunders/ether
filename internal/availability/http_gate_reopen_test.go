package availability

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestRetainedStremioHTTPReleasesReopenGateWithoutDebrid(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	now := time.Date(2026, 12, 10, 23, 30, 0, 0, time.UTC)

	// No Debrid providers and no Usenet providers — only a Stremio add-on whose
	// config defaults Protocol to ProtocolTorrent while emitting ProtocolHTTP
	// on-demand stream releases.
	cfg := config.Defaults(t.TempDir())
	cfg.Availability.Mode = config.ModePlayable
	cfg.Availability.MovieMode = config.ModePlayable
	cfg.Debrid.Providers = nil
	cfg.Usenet.Providers = nil

	c, err := catalog.New(db, nil, cfg.Catalog, nil, catalog.WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}

	httpMovie := core.Title{
		Key:                core.MovieKey(791523),
		Type:               core.TypeMovie,
		Title:              "Wildwood",
		Year:               2026,
		Released:           now.Add(-50 * 24 * time.Hour),
		HomeReleaseChecked: true,
		HomeReleased:       now.Add(-2 * 24 * time.Hour),
	}
	torrentMovie := core.Title{
		Key:                core.MovieKey(791524),
		Type:               core.TypeMovie,
		Title:              "Torrent Only",
		Year:               2026,
		Released:           now.Add(-30 * 24 * time.Hour),
		HomeReleaseChecked: true,
		HomeReleased:       now.Add(-2 * 24 * time.Hour),
	}
	for _, title := range []core.Title{httpMovie, torrentMovie} {
		if err := c.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO catalog_home_release(key,checked,earliest_ts,fallback_admitted,attempted_at,theatrical) VALUES(?,1,?,0,?,1)`,
			int64(title.Key), title.HomeReleased.Unix(), now.Unix()); err != nil {
			t.Fatal(err)
		}
	}

	feed := core.ReleaseFeed{
		ID:         "idx-nyd9ce",
		Name:       "Aios",
		Generation: "gen-stremio-1",
		Protocol:   core.ProtocolTorrent,
	}
	httpRel := core.Release{
		ID:             "rel-http-1",
		Name:           "Wildwood.2026.2160p.WEB-DL.DDP5.1.H.265-BYNDR",
		Indexer:        feed.Name,
		Protocol:       core.ProtocolHTTP,
		StreamURL:      "http://aiostreams.local/stream/1",
		StreamOnDemand: true,
	}
	torRel := core.Release{
		ID:       "rel-tor-1",
		Name:     "Torrent.Only.2026.2160p.WEB-DL.H.265-GRP",
		Indexer:  feed.Name,
		Protocol: core.ProtocolTorrent,
		InfoHash: "0123456789abcdef0123456789abcdef01234567",
	}
	httpPayload, _ := json.Marshal(httpRel)
	torPayload, _ := json.Marshal(torRel)

	for _, row := range []struct {
		id       string
		key      core.RatingKey
		payload  string
		title    string
		name     string
		protocol string
	}{
		{httpRel.ID, httpMovie.Key, string(httpPayload), httpMovie.Title, httpRel.Name, core.ProtocolHTTP},
		{torRel.ID, torrentMovie.Key, string(torPayload), torrentMovie.Title, torRel.Name, core.ProtocolTorrent},
	} {
		if _, err := db.ExecContext(ctx, `INSERT INTO availability_releases
 (id,rating_key,source_id,generation,payload,title,name,protocol,first_seen,last_seen,state)
 VALUES (?,?,?,?,?,?,?,?,?,?,'observed')`,
			row.id, int64(row.key), feed.ID, feed.Generation, row.payload, row.title, row.name, row.protocol, now.Unix(), now.Unix()); err != nil {
			t.Fatal(err)
		}
	}

	s, err := New(Deps{
		DB:        db,
		Config:    func() config.Config { return cfg },
		Feeds:     &fakeFeeds{sources: []core.ReleaseFeed{feed}},
		Catalog:   c,
		Validator: &gateSeedValidator{check: func(context.Context, *core.Title) (string, error) { return "", nil }},
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// Seed the current gate policy from retained availability_releases.
	complete, err := s.seedGatePolicy(ctx, s.discoverySnapshot())
	if err != nil || !complete {
		t.Fatalf("seedGatePolicy = (%v, %v), want (true, nil)", complete, err)
	}

	got := s.FilterDiscovery(ctx, []core.Title{httpMovie, torrentMovie})
	if len(got) != 1 || got[0].Key != httpMovie.Key {
		t.Fatalf("FilterDiscovery kept %v, want only HTTP movie %d", got, httpMovie.Key)
	}
	if !s.isGateOpen(ctx, s.currentGatePolicy(), httpMovie.Key) {
		t.Fatalf("expected availability_gate open for HTTP movie %d", httpMovie.Key)
	}
	if s.isGateOpen(ctx, s.currentGatePolicy(), torrentMovie.Key) {
		t.Fatalf("expected availability_gate closed for torrent movie %d without debrid", torrentMovie.Key)
	}
}

func TestVerifyChecksCurrentGatePolicyAndDoesNotSpendBudgetForHTTP(t *testing.T) {
	x := setup(t)
	ctx := t.Context()
	x.c.Availability.Monitor = false
	x.c.Availability.Verify = true
	x.c.Availability.Checks = 0 // zero NNTP check budget; HTTP verification must still proceed
	x.c.Usenet.Providers = nil
	x.c.Debrid.Providers = nil
	x.c.Indexers = []config.Indexer{{ID: "f", Name: "Aios", Kind: config.IndexerKindStremio, Enabled: true}}
	x.f.sources[0].Protocol = core.ProtocolTorrent

	title := x.cat.titles[core.MovieKey(1)]
	// Insert a stale availability_gate row from an older policy; verify() must still
	// verify this title under the current gate policy.
	if _, err := x.s.db.ExecContext(ctx, `INSERT INTO availability_gate(policy,rating_key,first_playable_at,source_id,updated_at) VALUES('stale-old-policy',?,1,'f',1)`, int64(title.Key)); err != nil {
		t.Fatal(err)
	}

	httpRel := x.release("http-rel")
	httpRel.Protocol = core.ProtocolHTTP
	httpRel.StreamURL = "http://aiostreams.local/stream/1"
	httpRel.StreamOnDemand = true
	if err := x.s.remember(ctx, x.f.sources[0], title, httpRel, x.s.policy()); err != nil {
		t.Fatal(err)
	}
	if err := x.s.Cycle(ctx); err != nil {
		t.Fatalf("Cycle(HTTP with stale old gate) = %v", err)
	}
	if !x.s.isGateOpen(ctx, x.s.currentGatePolicy(), title.Key) {
		t.Fatal("expected verify() to open gate for current policy despite stale old policy row")
	}
	st, err := x.s.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Message == "No playback provider is enabled." {
		t.Fatalf("Status message = %q, should recognize Stremio HTTP source", st.Message)
	}
	if st.Usage["checks"] != 0 {
		t.Fatalf("HTTP verify spent checks budget: %d", st.Usage["checks"])
	}
}

func TestProbeOneDueContinuesPastUnverifiedToCachedCandidate(t *testing.T) {
	x := setup(t)
	ctx := t.Context()
	x.c.Availability.Debrid = true
	x.c.Debrid.Providers = []config.DebridProvider{{Enabled: true, APIKey: "fake"}}
	x.f.sources[0].Protocol = core.ProtocolUsenet

	// Pre-home-release movie: an unverified first candidate does not open the gate,
	// so probeOneDue must keep checking later candidates in kept to find the cached torrent.
	preMovie := core.Title{
		Key:                core.MovieKey(99),
		Type:               core.TypeMovie,
		Title:              "Probe Film",
		Year:               2026,
		Released:           x.now.Add(-5 * 24 * time.Hour),
		HomeReleaseChecked: true,
		HomeReleased:       x.now.Add(14 * 24 * time.Hour),
	}
	x.cat.titles[preMovie.Key] = preMovie

	unverified := core.Release{ID: "rel-nzb", Name: "Probe.Film.2026.1080p.WEB-DL", Indexer: "Fake", Protocol: core.ProtocolUsenet, Size: 4 << 30}
	cachedTor := core.Release{ID: "rel-tor", Name: "Probe.Film.2026.1080p.WEB-DL", Indexer: "Fake", Protocol: core.ProtocolTorrent, InfoHash: "cafebabe", Size: 4 << 30}
	x.s.d.Search = func(context.Context, core.SearchRequest) ([]core.Release, error) {
		return []core.Release{unverified, cachedTor}, nil
	}
	x.s.d.CacheCheck = func(context.Context, []string) (map[string]bool, bool) {
		return map[string]bool{"cafebabe": true}, true
	}

	input := x.s.discoverySnapshot()
	if err := x.s.probeOneDue(ctx, preMovie, x.now.Unix(), 0, 1, false, input); err != nil {
		t.Fatal(err)
	}
	if !x.s.isGateOpen(ctx, input.gatePolicy, preMovie.Key) {
		t.Fatal("probeOneDue exited after first unverified candidate instead of checking cached second candidate")
	}
}
