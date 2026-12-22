package resolver

import (
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// seasonIndex answers each request by its season and episode and keeps what
// it was asked.
type seasonIndex struct {
	*keepIndex
	asked  []core.SearchRequest
	answer func(context.Context, core.SearchRequest) ([]core.Release, error)
}

func (i *seasonIndex) Search(ctx context.Context, q core.SearchRequest) ([]core.Release, error) {
	i.asked = append(i.asked, q)
	return i.answer(ctx, q)
}

func lanternEpisode(season, episode int) *core.Title {
	return &core.Title{Key: core.EpisodeKey(77, season, episode), Type: core.TypeEpisode, ShowTitle: "Paper Lanterns",
		Title: fmt.Sprintf("Chapter %d", episode), Season: season, Episode: episode, Runtime: 49 * time.Minute, ShowIDs: core.IDs{TVDB: 9077},
		Released: time.Date(2024, 1, episode, 0, 0, 0, 0, time.UTC)}
}

func lanternRow(id, name string, mb int64) core.Release {
	r := torrent(rel(id, name, mb))
	r.InfoHash, r.IndexerID = fmt.Sprintf("%x", sha1.Sum([]byte(id))), "idx"
	return r
}

func seasonService(t *testing.T, rows ...core.Release) (*Service, *seasonIndex) {
	t.Helper()
	idx := &seasonIndex{keepIndex: &keepIndex{t: t, fakeIndexer: &fakeIndexer{}}}
	idx.answer = func(context.Context, core.SearchRequest) ([]core.Release, error) { return slices.Clone(rows), nil }
	s := New(idx, nil, store.OpenTest(t), testCfg(), Options{
		SeriesNamesake: func(context.Context, core.RatingKey, string, int) (bool, error) { return false, nil }})
	t.Cleanup(func() { _ = s.Close() })
	return s, idx
}

func names(rows []core.Release) []string {
	out := []string{}
	for _, r := range rows {
		out = append(out, r.Name)
	}
	return out
}

// One season search is one request without anything of an episode, whichever
// episode asks, and gives every episode its own list: the packs of the season
// with that episode's target, and its singles, but no other's.
func TestReviewSeasonForKeep(t *testing.T) {
	pack := lanternRow("pack", "Paper.Lanterns.S02.1080p.WEB-DL.H264-GRP", 20000)
	part := lanternRow("range", "Paper.Lanterns.S02E01-E02.1080p.WEB-DL.H264-GRP", 4000)
	several := lanternRow("several", "Paper.Lanterns.S01-S03.1080p.WEB-DL.H264-GRP", 60000)
	wrong := lanternRow("wrongseason", "Paper.Lanterns.S03.1080p.WEB-DL.H264-GRP", 20000)
	one := lanternRow("single1", "Paper.Lanterns.S02E01.1080p.WEB-DL.H264-GRP", 2000)
	three := lanternRow("single003", "Paper.Lanterns.S02E03.1080p.WEB-DL.H264-GRP", 2000)
	s, idx := seasonService(t, wrong, pack, part, several, one, three)
	episodes := []core.KeepSeasonEpisode{{Title: lanternEpisode(2, 1), Profile: "1080p"}, {Title: lanternEpisode(2, 3), Profile: "1080p"}, {Title: lanternEpisode(2, 4), Profile: "deleted"}}
	got, err := s.ReviewSeasonForKeep(t.Context(), episodes)
	if err != nil || len(got) != 3 {
		t.Fatal(got, err)
	}
	if len(idx.asked) != 1 {
		t.Fatalf("%d requests", len(idx.asked))
	}
	for i, want := range [][]string{{one.Name, pack.Name, part.Name, several.Name}, {three.Name, pack.Name, several.Name}} {
		have := names(got[i].Eligible)
		slices.Sort(have)
		slices.Sort(want)
		if got[i].Err != nil || !slices.Equal(have, want) || got[i].Verdict(got[i].Err) != core.KeepReviewComplete {
			t.Errorf("episode %d: %v %v, want %v", i, have, got[i].Err, want)
		}
		for _, r := range got[i].Eligible {
			if r.Target == nil || r.Target.Episode != episodes[i].Title.Episode || r.Target.Season != 2 {
				t.Errorf("episode %d: %s has target %+v", i, r.Name, r.Target)
			}
		}
	}
	// What a stored list needs to hold a pack once and to say what it has.
	rows := map[string][]core.Release{}
	for _, review := range got[:2] {
		for _, r := range review.Eligible {
			rows[r.Name] = append(rows[r.Name], r)
		}
		for _, o := range review.RuledOut {
			rows[o.Release.Name] = append(rows[o.Release.Name], o.Release)
		}
	}
	for _, want := range []core.Release{pack, part, several, wrong} {
		same := rows[want.Name]
		if len(same) != 2 {
			t.Errorf("%s is in %d lists", want.Name, len(same))
			continue
		}
		for _, r := range same {
			id := r.ID
			if r.Target != nil && r.Target.PackID != "" {
				id = r.Target.PackID
			}
			if id != want.ID || r.IndexerID != want.IndexerID || r.TorrentInfoHash() != want.InfoHash || len(r.Info.Seasons) == 0 || !r.Info.FullSeason && len(r.Info.Episodes) != 2 {
				t.Errorf("%s: %s %s %s %+v", want.Name, id, r.IndexerID, r.TorrentInfoHash(), r.Info)
			}
		}
	}
	if !errors.Is(got[2].Err, ErrUnknownProfile) {
		t.Errorf("a missing profile: %v", got[2].Err)
	}

	// The same question from any episode of the season.
	if _, err := s.ReviewSeasonForKeep(t.Context(), []core.KeepSeasonEpisode{{Title: lanternEpisode(2, 9), Profile: "1080p"}}); err != nil {
		t.Fatal(err)
	}
	q := idx.asked[0]
	if !reflect.DeepEqual(q, idx.asked[1]) || q.Season != 2 || q.Episode != 0 || q.Type != core.TypeEpisode || q.IDs.TVDB != 9077 || !q.Released.IsZero() || q.EpisodeTitle != "" {
		t.Errorf("season request %+v, then %+v", q, idx.asked[1])
	}

	// The pick's way back: the same rows, and the title search does not
	// ask for the season.
	for _, i := range []int{0, 1} {
		rows, err := s.SearchSeasonForKeep(t.Context(), episodes[i].Title, "1080p")
		if err != nil || !reflect.DeepEqual(rows, got[i].Eligible) {
			t.Errorf("episode %d: found again %v %v, want %v", i, names(rows), err, names(got[i].Eligible))
		}
	}
	idx.asked = nil
	if _, err := s.SearchForKeep(t.Context(), episodes[0].Title, "1080p"); err != nil || len(idx.asked) != 1 || idx.asked[0].Episode != 1 {
		t.Errorf("title search %+v %v", idx.asked, err)
	}
}

// What has no season to ask for spends no request.
func TestKeepSeasonRefusals(t *testing.T) {
	s, idx := seasonService(t)
	film, special, dated, manual := matrixTitle(), lanternEpisode(0, 1), lanternEpisode(2, 1), lanternEpisode(2, 1)
	dated.Genres = []string{"Talk Show"}
	manual.ManualType = "episode"
	for name, title := range map[string]*core.Title{"none": nil, "film": film, "special": special, "manual": manual, "dated": dated} {
		if _, ok := s.KeepSeason(title); ok {
			t.Errorf("%s: has a season to ask for", name)
		}
		if _, err := s.ReviewSeasonForKeep(t.Context(), []core.KeepSeasonEpisode{{Title: title, Profile: "1080p"}}); !errors.Is(err, core.ErrNotFound) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(idx.asked) != 0 {
		t.Errorf("asked %+v", idx.asked)
	}
	if n, ok := s.KeepSeason(lanternEpisode(2, 1)); !ok || n != 2 {
		t.Error(n, ok)
	}
}

// Pins and missing answers are each episode's own or the whole season's.
func TestReviewSeasonVerdicts(t *testing.T) {
	pack := lanternRow("pack", "Paper.Lanterns.S02.1080p.WEB-DL.H264-GRP", 20000)
	first, second := lanternEpisode(2, 1), lanternEpisode(2, 2)
	episodes := []core.KeepSeasonEpisode{{Title: first, Profile: "1080p"}, {Title: second, Profile: "1080p"}}
	verdicts := func(s *Service) (out []core.KeepReviewVerdict) {
		t.Helper()
		got, err := s.ReviewSeasonForKeep(t.Context(), episodes)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range got {
			out = append(out, r.Verdict(r.Err))
		}
		return out
	}
	want := func(name string, got []core.KeepReviewVerdict, want ...core.KeepReviewVerdict) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", name, got, want)
		}
	}
	pin := func(s *Service, e *core.Title) {
		t.Helper()
		r := s.normalizeSearchResults(s.searchRequest(t.Context(), e), []core.Release{pack})[0]
		if _, err := s.PinWithFallback(t.Context(), e.Key, e.Title, r, "", false); err != nil {
			t.Fatal(err)
		}
	}
	s, idx := seasonService(t, pack)
	pin(s, first)
	want("one pinned", verdicts(s), core.KeepReviewPinned, core.KeepReviewComplete)
	if len(idx.asked) != 1 {
		t.Errorf("%d requests", len(idx.asked))
	}
	pin(s, second)
	want("all pinned", verdicts(s), core.KeepReviewPinned, core.KeepReviewPinned)
	if len(idx.asked) != 1 {
		t.Errorf("a season of pins asked %d times", len(idx.asked))
	}

	s, idx = seasonService(t)
	want("nothing found", verdicts(s), core.KeepReviewComplete, core.KeepReviewComplete)
	missing := func(rows ...core.Release) func(context.Context, core.SearchRequest) ([]core.Release, error) {
		return func(ctx context.Context, _ core.SearchRequest) ([]core.Release, error) {
			core.NoteSearchIncomplete(ctx)
			return rows, nil
		}
	}
	idx.answer = missing(pack)
	want("one source missing", verdicts(s), core.KeepReviewPartial, core.KeepReviewPartial)
	idx.answer = missing()
	want("no answer", verdicts(s), core.KeepReviewNoAnswer, core.KeepReviewNoAnswer)
}

// The rules hold for Usenet as for torrents once Keep takes it; until then no
// Usenet source is asked and no NZB is listed.
func TestReviewSeasonUsenet(t *testing.T) {
	nzb := func(id, name string, mb int64) core.Release {
		r := rel(id, name, mb)
		r.IndexerID = "news"
		return r
	}
	pack, single := nzb("npack", "Paper.Lanterns.S02.1080p.WEB-DL.H264-GRP", 20000), nzb("nsingle", "Paper.Lanterns.S02E01.1080p.WEB-DL.H264-GRP", 2000)
	other := nzb("nother", "Paper.Lanterns.S02E02.1080p.WEB-DL.H264-GRP", 2000)
	s, idx := seasonService(t)
	var torrentOnly bool
	idx.answer = func(ctx context.Context, _ core.SearchRequest) ([]core.Release, error) {
		torrentOnly = core.TorrentOnlySearch(ctx)
		return []core.Release{pack, single, other}, nil
	}
	for _, on := range []bool{false, true} {
		s.keepUsenet = on
		got, err := s.ReviewSeasonForKeep(t.Context(), []core.KeepSeasonEpisode{{Title: lanternEpisode(2, 1), Profile: "1080p"}})
		if err != nil || got[0].Err != nil {
			t.Fatal(on, got, err)
		}
		have, want := names(got[0].Eligible), []string{}
		if on {
			want = []string{pack.Name, single.Name}
		}
		slices.Sort(have)
		if !slices.Equal(have, want) || torrentOnly == on {
			t.Errorf("usenet %v: %v, torrents only %v", on, have, torrentOnly)
		}
		for _, r := range got[0].Eligible {
			if r.Name == pack.Name && (r.Target == nil || r.Target.PackID != "npack" || r.Target.Episode != 1) {
				t.Errorf("pack target %+v", r.Target)
			}
		}
	}
}
