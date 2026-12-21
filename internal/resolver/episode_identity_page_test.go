package resolver

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestVersionEpisodeIdentityPageUsesBoundedReleaseSetAndIdentityReads(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg := testCfg()
	cfg.Resolver.OneVersionPerResolution = false
	s := New(nil, nil, db, cfg, Options{EpisodeIdentity: c.EpisodeIdentity})
	defer s.Close()

	var titles []core.Title
	for i := range 24 {
		id := int64(4000 + i)
		show := core.ShowKey(id)
		name := fmt.Sprintf("Series %d", i)
		title := core.Title{Key: core.EpisodeKey(id, 1, 1), ShowKey: show, Type: core.TypeEpisode,
			Season: 1, Episode: 1, ShowTitle: name, Title: "Pilot"}
		for _, row := range []core.Title{
			{Key: show, Type: core.TypeShow, Title: name, Genres: []string{"Drama"}},
			title,
		} {
			if err := c.UpsertTitle(ctx, row, true); err != nil {
				t.Fatal(err)
			}
		}
		titles = append(titles, title)
		for _, n := range []int{3, 1, 2} {
			id := fmt.Sprintf("release-%d", n)
			insertIdentityPageRelease(t, s, title.Key, id, 1, n, core.Release{ID: id, Info: core.ReleaseInfo{Title: name}})
		}
	}

	readCtx, stats := store.WithQueryStats(ctx)
	page := s.WithVersionEpisodeIdentityPage(readCtx, nil, titles, true, func(*core.Title) bool { return true }, c)
	for i := range titles {
		title := &titles[i]
		wantSet := s.loadReleaseSet(ctx, title.Key)
		if wantSet == nil {
			t.Fatal("scalar release set read failed")
		}
		members, _, ok := s.releaseSetFor(page, title.Key)
		if !ok || !reflect.DeepEqual(members, wantSet.members) {
			t.Fatalf("%s release set = %+v, want %+v", title.Key, members, wantSet.members)
		}
		rels := make([]core.Release, len(members))
		for j, m := range members {
			rels[j] = m.rel
		}
		req := s.titleSearchRequest(title)
		got, want := s.localEpisodeIdentity(page, title, req, rels), s.localEpisodeIdentity(ctx, title, req, rels)
		if !reflect.DeepEqual(got, want) || !slices.Equal(got.Genres, []string{"Drama"}) {
			t.Fatalf("%s page identity = %+v, want %+v", title.Key, got, want)
		}
	}
	if got := stats.Queries(); got != 7 {
		t.Fatalf("24 cards used %d statements, want one release-set read plus six identity reads", got)
	}
}

func TestPlexVersionEpisodeIdentityPageBatchesLocalAutoBeforeSearch(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	const showID = 4050
	const showName = "Native Mystery"
	showKey := core.ShowKey(showID)
	if err := c.UpsertTitle(ctx, core.Title{Key: showKey, Type: core.TypeShow, Title: showName}, true); err != nil {
		t.Fatal(err)
	}
	idx := &identityPageLocalIndexer{files: make(map[int]core.Release)}
	var titles []core.Title
	for episode := 1; episode <= 24; episode++ {
		title := core.Title{Key: core.EpisodeKey(showID, 1, episode), ShowKey: showKey, Type: core.TypeEpisode,
			Season: 1, Episode: episode, ShowTitle: showName, Title: fmt.Sprintf("Episode %d", episode)}
		if err := c.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
		titles = append(titles, title)
		id := fmt.Sprintf("local-file:%d", episode)
		file := withParsed(rel(id, fmt.Sprintf("Native.Mystery.S01E%02d.1080p.WEB-DL.AAC2.0.H264-GRP.mkv", episode), 800))
		file.Protocol = "direct"
		idx.files[episode] = file
	}
	cfg := testCfg()
	cfg.Resolver.OneVersionPerResolution = false
	s := New(idx, nil, db, cfg, Options{EpisodeIdentity: c.EpisodeIdentity})
	defer s.Close()

	readCtx, stats := store.WithQueryStats(ctx)
	page := s.WithVersionEpisodeIdentityPage(readCtx, nil, titles, true, nil, c)
	caps := webCaps()
	caps.Protocol = "plex"
	for i := range titles {
		title := &titles[i]
		req := core.ResolveRequest{Title: title, Client: caps}
		got, err := s.VersionSlots(page, req, core.MaxVariants, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) == 0 || !got[0].Auto || got[0].Release.ID != idx.files[title.Episode].ID {
			t.Fatalf("%s local Auto missing from list: %+v", title.Key, got)
		}
		want, err := s.VersionSlots(ctx, req, core.MaxVariants, false)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("%s page versions = %+v, scalar versions = %+v, err = %v", title.Key, got, want, err)
		}
	}
	var namesakes, storedTitles int64
	for _, stmt := range stats.Statements() {
		sql := strings.ToUpper(stmt.SQL)
		if strings.Contains(sql, "WITH MATCHES AS") {
			namesakes += stmt.Count
		}
		if strings.Contains(sql, "WITH EPISODES AS") {
			storedTitles += stmt.Count
		}
	}
	if namesakes != 1 || storedTitles != 1 {
		t.Fatalf("24 native episodes used %d namesake statements and %d stored subtitle statements, want one each", namesakes, storedTitles)
	}
}

type identityPageLocalIndexer struct {
	nativeLocalTestIndexer
	files map[int]core.Release
}

func (i *identityPageLocalIndexer) NativeLocalFileReleases(_ context.Context, req core.SearchRequest) []core.Release {
	if file, ok := i.files[req.Episode]; ok {
		return []core.Release{file}
	}
	return nil
}

func TestReleaseSetPagePreservesCapAndRejectsInvalidatedSnapshots(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(nil, nil, db, testCfg(), Options{})
	defer s.Close()
	capped, changed, other := core.EpisodeKey(4100, 1, 1), core.EpisodeKey(4101, 1, 1), core.EpisodeKey(4102, 1, 1)
	// Malformed descriptors still consume their SQL slots. A valid row
	// after those slots cannot appear in a page that a single read omits.
	if _, err := db.ExecContext(ctx, `WITH RECURSIVE slots(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM slots WHERE n<?)
		INSERT INTO resolver_release_set(rating_key,member,batch,seq,release_json)
		SELECT ?, 'malformed-'||n, 1, n, '{' FROM slots`, maxReleaseSetMembers, capped); err != nil {
		t.Fatal(err)
	}
	insertIdentityPageRelease(t, s, capped, "outside-cap", 1, maxReleaseSetMembers+1, core.Release{ID: "outside-cap"})
	insertIdentityPageRelease(t, s, changed, "old", 1, 1, core.Release{ID: "old"})
	insertIdentityPageRelease(t, s, other, "stable", 1, 1, core.Release{ID: "stable"})

	readCtx, stats := store.WithQueryStats(ctx)
	page := s.withReleaseSetPage(readCtx, []core.RatingKey{capped, changed, other, other})
	cold := s.loadReleaseSet(ctx, capped)
	got, _, ok := s.releaseSetFor(page, capped)
	if cold == nil || ok || len(got) != 0 || !reflect.DeepEqual(got, cold.members) {
		t.Fatalf("capped set read crossed its pre-decode limit: %+v", got)
	}
	if got := stats.Queries(); got != 1 {
		t.Fatalf("three distinct keys used %d statements, want one", got)
	}

	// Publish after the page read. The later row must beat the request's
	// old stored snapshot, even while other cards still carry that snapshot.
	if key := s.addToReleaseSet(changed, []core.Release{{ID: "published"}}, s.loadReleaseSet(ctx, changed)); key != changed {
		t.Fatalf("could not publish release set for %s", changed)
	}
	members, _, ok := s.releaseSetFor(page, changed)
	if !ok || len(members) != 2 || members[1].rel.ID != "published" {
		t.Fatalf("page hid the concurrent publication: %+v", members)
	}

	page = s.withReleaseSetPage(readCtx, []core.RatingKey{other})
	if _, err := db.ExecContext(ctx, `DELETE FROM resolver_release_set WHERE rating_key=?`, other); err != nil {
		t.Fatal(err)
	}
	insertIdentityPageRelease(t, s, other, "new", 1, 1, core.Release{ID: "new"})
	s.applyRemote(ctx, nil, true)
	members, _, ok = s.releaseSetFor(page, other)
	if !ok || len(members) != 1 || members[0].rel.ID != "new" {
		t.Fatalf("cluster invalidation replayed a stale page set: %+v", members)
	}
}

func insertIdentityPageRelease(t *testing.T, s *Service, key core.RatingKey, member string, batch, seq int, release core.Release) {
	t.Helper()
	raw, err := json.Marshal(release)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(t.Context(), `INSERT INTO resolver_release_set(rating_key,member,batch,seq,release_json) VALUES(?,?,?,?,?)`,
		key, member, batch, seq, string(raw)); err != nil {
		t.Fatal(err)
	}
}
