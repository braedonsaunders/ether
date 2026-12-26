package experience

import (
	"context"
	"slices"
	"strings"
	"unicode"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// seenNow asks for each row and each entry what was asked when the rows were made, with the
// titles as they are now. What can't be told is forbidden, and a row whose name tells of a
// title that the viewer may not see goes with it.
func (s *RowsService) seenNow(ctx context.Context, viewer *core.User, made []frontend.Row, titles map[core.RatingKey]core.Title) ([]frontend.Row, error) {
	if !s.d.Active(ctx, viewer) {
		return nil, core.ErrNotFound
	}
	rows := make([]frontend.Row, len(made))
	shown := make([][]frontend.RowEntry, len(made)) // what the row had for each entry below
	for i, row := range made {
		rows[i] = row
		rows[i].Entries = make([]frontend.RowEntry, 0, len(row.Entries))
		for _, entry := range row.Entries {
			as := entry
			if entry.Kind == frontend.RowEntryTitle {
				if entry.Title == nil {
					continue
				}
				title, there := titles[entry.Title.Key]
				if !there {
					continue
				}
				entry.Title = &title
			}
			rows[i].Entries, shown[i] = append(rows[i].Entries, entry), append(shown[i], as)
		}
	}
	if s.d.PrefetchTitles != nil {
		var shows []core.RatingKey
		for _, row := range rows {
			for _, entry := range row.Entries {
				if entry.Kind != frontend.RowEntryTitle || entry.Title == nil {
					continue
				}
				if show := seriesOfTitle(*entry.Title); show != 0 && show != entry.Title.Key && !slices.Contains(shows, show) {
					shows = append(shows, show)
				}
			}
		}
		if len(shows) > 0 {
			s.d.PrefetchTitles(ctx, shows)
		}
	}
	if s.d.PrepareRows != nil {
		ctx = s.d.PrepareRows(ctx, viewer, rows)
	}
	seen := make([]frontend.Row, 0, len(rows))
	for i, row := range rows {
		if IsSurfaceRow(row) {
			seen = append(seen, row)
			continue
		}
		if !s.d.AllowRow(ctx, viewer, row) || !s.nameSeen(ctx, viewer, row) {
			continue
		}
		entries := make([]frontend.RowEntry, 0, len(row.Entries))
		for n, entry := range row.Entries {
			if entryIdentity(entry) != "" && s.permitted(ctx, viewer, entry) {
				entries = append(entries, shown[i][n])
			}
		}
		if len(entries) == 0 {
			continue
		}
		row.Entries = entries
		seen = append(seen, row)
	}
	return seen, ctx.Err()
}

// nameSeen reports whether the viewer may read the name of a row. A row made for a title
// ("Because You Watched …") has its key in the identifier or its Key. The name that an AI
// model has written can tell of any title, and one for a title of a plugin or an own folder
// of a library they have lost: those only an owner without limits is sure to see.
func (s *RowsService) nameSeen(ctx context.Context, viewer *core.User, row frontend.Row) bool {
	all := viewer.IsOwner && !viewer.Delegated && viewer.MaxContentRating == "" && !frontend.LibraryRestricted(viewer)
	of := row.ID + "/" + row.Key
	if strings.Contains(of, "llm.") && !all {
		return false
	}
	for _, part := range strings.FieldsFunc(of, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		key, err := core.ParseRatingKey(part)
		if err != nil {
			continue
		}
		switch key.Kind() {
		case core.KindMovie, core.KindShow, core.KindSeason, core.KindEpisode:
		case core.KindLocal:
			if !all {
				return false
			}
			continue
		default:
			continue
		}
		title, err := s.d.Visibility.GetTitle(ctx, key)
		if err != nil || title == nil || !s.d.Visibility.Playable(ctx, viewer, title) {
			return false
		}
	}
	return true
}
