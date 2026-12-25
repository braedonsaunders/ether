package experience

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// localEpisodeList is the stored, aired episodes of one show or season that
// a viewer may see, newest first.
type localEpisodeList struct {
	Items []core.Title
	// Complete is false when the show's catalogue page was capped.
	Complete bool
}

// localEpisodesMany is LocalEpisodes for a page of shows and seasons. Every
// show's aired episodes come from one batched read, the series for inherited
// policy from one more, and availability is judged in one pass, so a list
// of series costs the same few statements however many it holds. Keys that
// are not shows or seasons are left out.
func (s *Service) localEpisodesMany(ctx context.Context, viewer *core.Viewer, keys []core.RatingKey) (map[core.RatingKey]localEpisodeList, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	if s == nil || s.d.AiredEpisodes == nil || s.d.Visibility.SectionFor == nil {
		return nil, core.ErrNotFound
	}
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return nil, err
	}
	tree, shows, err := s.localEpisodeTree(ctx, keys)
	if err != nil {
		return nil, err
	}
	out := make(map[core.RatingKey]localEpisodeList, len(keys))
	if len(shows) == 0 {
		return out, nil
	}
	pages, err := s.airedShowEpisodesMany(ctx, shows)
	if err != nil {
		return nil, err
	}
	// The type check alone knows only Movies and TV Shows. A series counts
	// through any library the viewer may open, so it is judged per series.
	vis := withoutSectionCheck(s.d.Visibility)
	titles := make(map[core.RatingKey]core.Title, len(shows))
	if s.d.CachedGetMany != nil {
		// Episodes inherit their series' policy; read every series once.
		parents, err := s.d.CachedGetMany(ctx, shows)
		if err != nil {
			return nil, err
		}
		vis.GetTitle = func(_ context.Context, key core.RatingKey) (*core.Title, error) {
			title, ok := parents[key]
			if !ok || title.Key != key {
				return nil, core.ErrNotFound
			}
			return &title, nil
		}
		for _, series := range parents {
			titles[series.Key] = series
		}
	}
	series := make([]core.Title, 0, len(shows))
	for _, show := range shows {
		title, ok := titles[show]
		if !ok {
			// Admission reads only the key and type.
			title = core.Title{Key: show, Type: core.TypeShow}
		}
		series = append(series, title)
	}
	// One question for all of them, not one for each series and library.
	inLibrary := s.sectionOrFilterAllowedBatch(ctx, v, series, s.d.Visibility.SectionFor)
	// The checks s.visible makes per episode, with availability judged for
	// all of them at once. Their stored facts are read once, too: a viewer with
	// a share label would ask the database for each episode and its series.
	evidence := slices.Clone(series)
	for _, show := range shows {
		if inLibrary[show] {
			evidence = append(evidence, pages[show].Items...)
		}
	}
	checked := s.preparePageVisibility(ctx, v, evidence)
	var candidates []core.Title
	for _, show := range shows {
		for _, title := range pages[show].Items {
			if title.Type != core.TypeEpisode {
				continue
			}
			if inLibrary[show] && vis.Playable(checked, v, &title) {
				candidates = append(candidates, title)
			}
		}
	}
	shown := make(map[core.RatingKey]bool, len(candidates))
	for _, title := range vis.Available(checked, v, candidates) {
		shown[title.Key] = true
	}
	for _, key := range keys {
		parent, ok := tree[key]
		if !ok {
			continue
		}
		page := pages[parent.show]
		list := localEpisodeList{Items: make([]core.Title, 0, len(page.Items)), Complete: page.Total == len(page.Items)}
		for _, title := range page.Items {
			if key.Kind() == core.KindSeason && title.Season != parent.season {
				continue
			}
			if shown[title.Key] {
				list.Items = append(list.Items, title)
			}
		}
		out[key] = list
	}
	return out, nil
}

type localEpisodeContainer struct {
	show   core.RatingKey
	season int
}

// localEpisodeTree resolves the bounded page's season rows together before
// grouping them by their effective series and season number.
func (s *Service) localEpisodeTree(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]localEpisodeContainer, []core.RatingKey, error) {
	var seasons []core.RatingKey
	for _, key := range keys {
		if key.Kind() == core.KindSeason {
			seasons = append(seasons, key)
		}
	}
	var stored map[core.RatingKey]core.Title
	if len(seasons) > 0 && s.d.CachedGetMany != nil {
		var err error
		stored, err = s.d.CachedGetMany(ctx, seasons)
		if err != nil {
			return nil, nil, err
		}
	}
	tree := make(map[core.RatingKey]localEpisodeContainer, len(keys))
	seen := map[core.RatingKey]bool{}
	var shows []core.RatingKey
	for _, key := range keys {
		var parent localEpisodeContainer
		switch key.Kind() {
		case core.KindShow:
			parent.show = key
		case core.KindSeason:
			if row, ok := stored[key]; ok {
				parent.show, parent.season = seriesOfTitle(row), row.Season
			} else {
				parent.show, parent.season = key.Parent(), key.Season()
			}
		}
		if parent.show == 0 {
			continue
		}
		tree[key] = parent
		if !seen[parent.show] {
			shows = append(shows, parent.show)
			seen[parent.show] = true
		}
	}
	return tree, shows, nil
}

// localEpisodeCap is the most stored episodes a show's local list holds; a
// show with more aired episodes has an incomplete list.
const localEpisodeCap = 500

// airedShowEpisodesMany reads at most localEpisodeCap stored episodes per
// show. A seasons page asks once per season; the request memo keeps each
// show to a single read, and the shows it has not seen are read in one
// batch.
func (s *Service) airedShowEpisodesMany(ctx context.Context, shows []core.RatingKey) (map[core.RatingKey]core.Page, error) {
	out := make(map[core.RatingKey]core.Page, len(shows))
	memo := frontend.RequestMemoFrom(ctx)
	var missing []core.RatingKey
	if memo != nil {
		memo.Mu.Lock()
		for _, show := range shows {
			if hit, ok := memo.Aired[show]; ok {
				if hit.Err != nil {
					memo.Mu.Unlock()
					return nil, hit.Err
				}
				out[show] = core.Page{Items: append([]core.Title(nil), hit.Items...), Total: hit.Total}
				continue
			}
			missing = append(missing, show)
		}
		memo.Mu.Unlock()
	} else {
		missing = shows
	}
	if len(missing) == 0 {
		return out, nil
	}
	var read map[core.RatingKey]core.Page
	var err error
	if s.d.AiredEpisodesMany != nil && len(missing) > 1 {
		read, err = s.d.AiredEpisodesMany(ctx, missing, localEpisodeCap)
	} else {
		read = make(map[core.RatingKey]core.Page, len(missing))
		for _, show := range missing {
			page, e := s.d.AiredEpisodes(ctx, show, 0, localEpisodeCap)
			if e != nil {
				err = e
				break
			}
			read[show] = page
		}
	}
	if err != nil {
		return nil, err
	}
	if memo != nil {
		memo.Mu.Lock()
		if memo.Aired == nil {
			memo.Aired = map[core.RatingKey]frontend.AiredMemo{}
		}
		for _, show := range missing {
			if _, ok := memo.Aired[show]; !ok {
				page := read[show]
				memo.Aired[show] = frontend.AiredMemo{Items: append([]core.Title(nil), page.Items...), Total: page.Total}
			}
		}
		memo.Mu.Unlock()
	}
	for _, show := range missing {
		out[show] = read[show]
	}
	return out, nil
}
