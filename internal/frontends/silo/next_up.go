package silo

import (
	"net/http"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// separateNextUp keeps a show in one of the two rows: a title in Continue
// Watching leaves Next Up, with its show. On Home, the shows that follow in
// the viewer's Next Up order take the freed places. Only the Continue Watching
// cards the page delivers count, so no show is missing from both rows.
func (i *instance) separateNextUp(r *http.Request, v *frontend.Viewer, placement frontend.Placement, view string, sections []projectedSection, limit int) []projectedSection {
	taken := map[frontend.RatingKey]bool{}
	take := func(t frontend.Title) bool {
		show := t.EpisodeShowKey()
		if taken[t.Key] || show != 0 && taken[show] {
			return false
		}
		taken[t.Key] = true
		if show != 0 {
			taken[show] = true
		}
		return true
	}
	for _, section := range sections {
		if section.collection || section.row.Purpose != frontend.RowContinue {
			continue
		}
		titles := rowTitles(section.row)
		if limit > 0 {
			titles = titles[:min(limit, len(titles))]
		}
		for _, title := range titles {
			take(title)
		}
	}
	if len(taken) == 0 {
		return sections
	}
	resumed := len(taken)
	out := make([]projectedSection, 0, len(sections))
	for _, section := range sections {
		if section.collection || section.row.Purpose != frontend.RowNextUp {
			out = append(out, section)
			continue
		}
		row := sectionTitleRow(section.row)
		wanted := len(row.Items)
		kept := make([]frontend.RowEntry, 0, wanted)
		keep := func(row frontend.Row) {
			for n, title := range row.Items {
				if len(kept) < wanted && take(title) {
					entry := frontend.RowEntry{Kind: frontend.RowEntryTitle, Title: &row.Items[n]}
					if n < len(row.Entries) {
						entry = row.Entries[n]
					}
					kept = append(kept, entry)
				}
			}
		}
		keep(row)
		if len(kept) < wanted && placement == frontend.PlacementHome && view == "" {
			more, err := i.snapshotRows(r, frontend.RowRequest{Viewer: v, Device: device(r), Placement: placement,
				Purpose: frontend.RowNextUp, Limit: min(wanted+resumed, maxSectionItemLimit)})
			if err != nil {
				// The row stays short; the page still opens.
				i.logSectionError("next-up", placement, view, row.ID, err)
			}
			for _, extra := range more {
				if extra.Purpose == frontend.RowNextUp {
					keep(sectionTitleRow(extra))
				}
			}
		}
		if len(kept) == 0 {
			continue
		}
		row.Items, row.Entries = nil, kept
		section.row, section.count = row, len(kept)
		section.metadata["item_limit"] = len(kept)
		out = append(out, section)
	}
	return out
}
