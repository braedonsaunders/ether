package keep

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// ErrNotCatalogued: the catalogue has no such show.
var ErrNotCatalogued = errors.New("keep: the show is not in the catalogue")

// PreviewState is what a policy would do with an episode.
type PreviewState string

const (
	PreviewIncluded PreviewState = "included" // kept, and out
	PreviewUpcoming PreviewState = "upcoming" // kept once it is out
	PreviewLeftOut  PreviewState = "left-out"
)

// PreviewCounts counts episodes, of a show or of one season. Those the
// catalogue has not stored are Unknown if the policy would keep them, and
// left out otherwise, as far as the provider's count tells of them.
type PreviewCounts struct {
	Included, Upcoming, LeftOut, Unknown int
	Kept                                 int // kept now, whatever the policy says
}

func (c *PreviewCounts) add(o PreviewCounts) {
	c.Included += o.Included
	c.Upcoming += o.Upcoming
	c.LeftOut += o.LeftOut
	c.Unknown += o.Unknown
	c.Kept += o.Kept
}

// PreviewSeason is a season of the show, or one that the policy chooses and
// the catalogue does not know.
type PreviewSeason struct {
	Season   int
	Chosen   bool
	Complete bool // every episode its provider counts is stored
	Episodes int  // the provider's count, or the stored episodes if more
	PreviewCounts
	// Progress is how far the show has come with it as it is kept now, whatever
	// the policy says; nil if it keeps nothing of it.
	Progress *SeasonProgress
}

// PreviewEpisode is a stored episode and what the policy would do with it.
type PreviewEpisode struct {
	core.ListedEpisode
	State PreviewState
	By    Clause
	Aired bool
	Kept  *Entry // its own keep, if it is kept now
}

// At is when the episode is out, if that is known.
func (e PreviewEpisode) At() time.Time { return earliest(e.AirDate, e.PlayableAt) }

// Preview is what a policy would keep of a show, from what is stored.
type Preview struct {
	Show  core.EpisodeList // without its episodes
	At    time.Time
	Since time.Time
	// Complete: every episode the policy would keep now is known. New
	// episodes can always be announced.
	Complete bool
	PreviewCounts
	Next     *PreviewEpisode // the next one to come that has a date
	Seasons  []PreviewSeason
	Total    int // the episodes listed, on all pages
	Episodes []PreviewEpisode
}

// Preview tells what p would keep of a show, and lists the given page (from 1)
// of its stored episodes, or of those of one season. It writes nothing and
// asks no provider and no indexer: a season that was not loaded is not
// complete, and a copy on an account that no kept title uses is not known
// here. A policy without Since counts from now.
func (s Service) Preview(ctx context.Context, who Principal, show core.RatingKey, p Policy, season *int, page, limit int) (Preview, error) {
	if !who.allows("sources.manage") {
		return Preview{}, ErrForbidden
	}
	if page < 1 || limit < 1 {
		return Preview{}, ErrListQuery
	}
	if s.Episodes == nil {
		return Preview{}, ErrClosing
	}
	list, err := s.Episodes(ctx, show)
	if errors.Is(err, core.ErrNotFound) {
		return Preview{}, ErrNotCatalogued
	}
	if err != nil {
		return Preview{}, err
	}
	now, err := s.Store.DatabaseTime(ctx)
	if err != nil {
		return Preview{}, err
	}
	if p.Since.IsZero() {
		p.Since = now
	}
	var out Preview
	err = s.Store.snapshot(ctx, func(st *Store) error {
		kept, err := st.keptEpisodes(ctx, list.Show)
		if err != nil {
			return err
		}
		out = previewOf(list, p, now, kept)
		accounts, err := st.accountsNow(ctx, s.configured(), ``)
		if err != nil {
			return err
		}
		progress, err := st.seasonProgress(ctx, list.Show, accounts)
		if err != nil {
			return err
		}
		for i := range out.Seasons {
			if p, ok := progress[out.Seasons[i].Season]; ok {
				out.Seasons[i].Progress = &p
			}
		}
		first, last := 0, len(out.Episodes)
		if season != nil {
			first, _ = slices.BinarySearchFunc(out.Episodes, *season, func(e PreviewEpisode, n int) int { return cmp.Compare(e.Season, n) })
			last, _ = slices.BinarySearchFunc(out.Episodes, *season+1, func(e PreviewEpisode, n int) int { return cmp.Compare(e.Season, n) })
		}
		out.Total = last - first
		first = min(first+(page-1)*limit, last)
		out.Episodes = out.Episodes[first:min(first+limit, last)]
		return st.readKeptEpisodes(ctx, out.Episodes, kept, s.configured())
	})
	if err != nil {
		return Preview{}, err
	}
	return out, nil
}

// configured is the evidence of the accounts that are set up, none if that is not known.
func (s Service) configured() Evidence {
	e := Evidence{Configured: map[string]string{}}
	if s.Configured != nil {
		maps.Copy(e.Configured, s.Configured())
	}
	return e
}

// wantsUnlisted reports whether p would keep episodes of a season that the
// show may have and the list lacks. A season that p names is told by itself;
// only of the specials is nothing said if no season 0 is listed.
func (p Policy) wantsUnlisted(l core.EpisodeList) bool {
	return p.All || p.Future ||
		p.Specials && !slices.ContainsFunc(l.Seasons, func(s core.ListedSeason) bool { return s.Season == 0 })
}

// previewOf applies p to every episode of a list, and to those missing from it.
func previewOf(list core.EpisodeList, p Policy, now time.Time, kept map[core.RatingKey]int64) Preview {
	episodes, missing := members(list)
	out := Preview{At: now, Since: p.Since, Complete: list.Listed || !p.wantsUnlisted(list), Episodes: make([]PreviewEpisode, len(episodes))}
	counts, stored := map[int]*PreviewCounts{}, map[int]int{}
	of := func(season int) *PreviewCounts {
		if counts[season] == nil {
			counts[season] = &PreviewCounts{}
		}
		return counts[season]
	}
	for i, m := range episodes {
		e, n := PreviewEpisode{ListedEpisode: list.Episodes[i], State: PreviewLeftOut, Aired: m.Aired(now)}, of(m.Season)
		var monitored bool
		switch monitored, e.By = Monitored(p, m); {
		case !monitored:
			n.LeftOut++
		case e.Aired:
			e.State = PreviewIncluded
			n.Included++
		default:
			e.State = PreviewUpcoming
			n.Upcoming++
		}
		if kept[e.Key] != 0 {
			n.Kept++
		}
		stored[m.Season]++
		out.Episodes[i] = e
		if at := e.At(); e.State == PreviewUpcoming && !at.IsZero() && (out.Next == nil || at.Before(out.Next.At())) {
			next := e
			out.Next = &next
		}
	}
	seasons := slices.Clone(list.Seasons)
	for _, n := range p.Seasons {
		if n > 0 && !slices.ContainsFunc(seasons, func(s core.ListedSeason) bool { return s.Season == n }) {
			seasons = append(seasons, core.ListedSeason{Season: n})
		}
	}
	slices.SortFunc(seasons, func(a, b core.ListedSeason) int { return cmp.Compare(a.Season, b.Season) })
	for _, s := range seasons {
		n := of(s.Season)
		m := missing[s.Season]
		m.Season = s.Season
		wanted, _ := Monitored(p, m)
		if unseen := max(s.Count-stored[s.Season], 0); wanted {
			n.Unknown = unseen
		} else {
			n.LeftOut += unseen
		}
		out.Complete = out.Complete && (s.Whole || !wanted)
		out.Seasons = append(out.Seasons, PreviewSeason{Season: s.Season, Chosen: p.chooses(s.Season), Complete: s.Whole,
			Episodes: max(s.Count, stored[s.Season]), PreviewCounts: *n})
		out.PreviewCounts.add(*n)
	}
	out.Show = list
	out.Show.Episodes = nil
	return out
}

// keptEpisodes are the show's episodes that are kept, by a person or for the
// show, with their keeps.
func (s *Store) keptEpisodes(ctx context.Context, show core.RatingKey) (map[core.RatingKey]int64, error) {
	kept := map[core.RatingKey]int64{}
	err := s.each(ctx, `SELECT id,title_key FROM keep_titles WHERE scope='title' AND slot=? AND title_key IN (SELECT key FROM catalog_titles WHERE show_key=? AND type='episode')`, func(rows *sql.Rows) error {
		var id int64
		var key core.RatingKey
		err := rows.Scan(&id, &key)
		kept[key] = id
		return err
	}, AutoSlot, int64(show))
	return kept, err
}

// readKeptEpisodes reads the keeps of the kept episodes of a page.
func (s *Store) readKeptEpisodes(ctx context.Context, episodes []PreviewEpisode, kept map[core.RatingKey]int64, e Evidence) error {
	var ids []int64
	at := map[core.RatingKey]int{}
	for i, e := range episodes {
		if id := kept[e.Key]; id != 0 {
			ids, at[e.Key] = append(ids, id), i
		}
	}
	if len(ids) == 0 {
		return nil
	}
	if ready, err := s.applied(ctx, "keep", 18, jobColumnsStep); err != nil || !ready {
		return cmp.Or(err, ErrPending)
	}
	var page Page
	if err := s.readKeeps(ctx, &page, ids, e); err != nil {
		return err
	}
	for i, k := range page.Keeps {
		episodes[at[k.TitleKey]].Kept = &page.Keeps[i]
	}
	return nil
}
