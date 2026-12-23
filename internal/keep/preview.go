package keep

import (
	"cmp"
	"context"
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
	ID    string // who it is ("tvdb:22"), for ChooseEpisode; empty if that is not known
	State PreviewState
	By    Clause
	Aired bool
	Kept  *Entry // its own keep, if it is kept now
	Goes  bool   // LetGo has it
	keep  int64  // the ID of its keep, or 0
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

	// Policy is what was asked for, with its Since. Of a show that somebody keeps
	// KeepID and Revision name what LetGo was worked out for: what goes if the one who
	// asks wants this of it. That is nil if it is not known.
	Policy           Policy
	KeepID, Revision int64
	LetGo            *LetGo
}

// Preview tells what p would keep of a show, and lists the given page (from 1)
// of its stored episodes, or of those of one season. It writes nothing and
// asks no provider and no indexer: a season that was not loaded is not
// complete, and a copy on an account that no kept title uses is not known
// here. A policy without Since counts from now, or as who has it now. Without a
// policy it is of what everybody else wants: of a stop.
func (s Service) Preview(ctx context.Context, who Principal, show core.RatingKey, p *Policy, season *int, page, limit int) (Preview, error) {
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
	var out Preview
	err = s.Store.snapshot(ctx, func(st *Store) error {
		if err := st.showReady(ctx); err != nil {
			return err
		}
		sh, err := st.findShow(ctx, list.Show)
		if err != nil {
			return err
		}
		wishes := map[Reason]Policy{}
		if sh.kept {
			if wishes, err = st.wishes(ctx, sh.id); err != nil {
				return err
			}
		}
		var policy Policy
		if mine := wishes[who.reason()]; p != nil {
			if policy = p.since(mine, now); policy.Since.IsZero() {
				policy.Since = now
			}
			wishes[who.reason()] = policy
		} else {
			delete(wishes, who.reason())
			policy = together(wishes)
		}
		then := sh
		then.left = rests(wishes)
		if out, err = st.previewShow(ctx, list, policy, then, now); err != nil {
			return err
		}
		if sh.kept {
			out.KeepID, out.Revision = sh.id, sh.revision
			if out.LetGo, err = st.lettingGo(ctx, sh, wishes, &list); err != nil {
				return err
			}
			for i, e := range out.Episodes {
				out.Episodes[i].Goes = out.LetGo != nil && out.LetGo.keeps[e.keep]
			}
		}
		out.Policy = policy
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
		return st.readKeptEpisodes(ctx, out.Episodes, s.configured())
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

// previewOf applies p to every episode of a list, and to those missing from it. choice
// is what people said of single episodes.
func previewOf(list core.EpisodeList, p Policy, now time.Time, kept map[core.RatingKey]int64, choice func(core.RatingKey) *bool) Preview {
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
		e.ID, m.Choice = listedID(e.ListedEpisode, list.Order), choice(e.Key)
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
		if e.keep = kept[e.Key]; e.keep != 0 {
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

// readKeptEpisodes reads the keeps of the kept episodes of a page.
func (s *Store) readKeptEpisodes(ctx context.Context, episodes []PreviewEpisode, e Evidence) error {
	var ids []int64
	at := map[int64]int{}
	for i, e := range episodes {
		if e.keep != 0 {
			ids, at[e.keep] = append(ids, e.keep), i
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
		episodes[at[k.ID]].Kept = &page.Keeps[i]
	}
	return nil
}
