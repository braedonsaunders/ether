package livetv

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// The channels for a viewer's Home are worked out by a background worker, and a
// restart forgets them. The last ones stay beside the last offer, so that the
// first Home after a start has its Live TV rows. They are no more than a list of
// what to look at: whoever reads it asks for the rights and the airings of now.

// shortlistKeptEvery limits how often a changing list is written.
const shortlistKeptEvery = 5 * time.Minute

// keptState is the part of an entry that stays when its revision moves.
type keptState struct {
	// kept is the list from before the start, until a complete check has replaced it.
	// keptRead: it was asked for. keptAt is when this server last wrote its own.
	kept     *keptShortlist
	keptRead bool
	keptAt   time.Time
}

type keptShortlist struct {
	Home    []string                `json:"home,omitempty"`
	Rows    map[string][]keptAiring `json:"rows,omitempty"`
	History bool                    `json:"history,omitempty"`
}

type keptAiring struct {
	Channel string `json:"c"`
	Start   int64  `json:"s"` // Unix milliseconds
}

func shortlistName(app string) string { return app + ".shortlist" }

// loadShortlist returns the list a start has left behind, nil without one.
func (s *Service) loadShortlist(ctx context.Context, key appAudience) *keptShortlist {
	if s.o.Offers == nil {
		return nil
	}
	// The page does without it when the database is slow.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	saved, err := s.o.Offers.LoadLiveOffers(ctx, shortlistName(key.app), []int64{key.user})
	if err != nil {
		s.o.Logger.Debug("read the kept Live TV shortlist", "err", err)
		return nil
	}
	var kept keptShortlist
	if body := saved[key.user]; body == nil || json.Unmarshal(body, &kept) != nil {
		return nil
	}
	return &kept
}

func (s *Service) keepShortlist(ctx context.Context, key appAudience, kept keptShortlist) {
	body, err := json.Marshal(kept)
	if err == nil {
		err = s.o.Offers.SaveLiveOffer(ctx, shortlistName(key.app), key.user, body)
	}
	if err != nil {
		s.o.Logger.Debug("keep the Live TV shortlist", "err", err)
	}
}

func shortlistOf(a appAvailability) keptShortlist {
	kept := keptShortlist{Home: a.homeIDs, History: a.liveHistory}
	for kind, row := range a.liveRows {
		if kept.Rows == nil {
			kept.Rows = make(map[string][]keptAiring, len(a.liveRows))
		}
		for _, airing := range row[:min(len(row), homeChannelLimit)] {
			kept.Rows[kind] = append(kept.Rows[kind], keptAiring{airing.channel, airing.start.UnixMilli()})
		}
	}
	return kept
}

// fill adds the kept list behind what a has. The answer stays pending.
func (k *keptShortlist) fill(a *appAvailability) {
	ids := slices.Clone(a.homeIDs)
	for _, id := range k.Home {
		if len(ids) < homeChannelLimit && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	a.homeIDs = ids
	if len(a.liveRows) == 0 {
		a.liveHistory = k.History
	}
	// A page may be reading the present rows.
	rows := maps.Clone(a.liveRows)
	if rows == nil {
		rows = make(map[string][]homeAiring, len(k.Rows))
	}
	for kind, kept := range k.Rows {
		if !core.IsLiveHomeSource(kind) {
			continue
		}
		row := slices.Clone(rows[kind])
		for _, airing := range kept {
			if !slices.ContainsFunc(row, func(a homeAiring) bool { return a.channel == airing.Channel }) {
				row = append(row, homeAiring{channel: airing.Channel, start: time.UnixMilli(airing.Start)})
			}
		}
		rows[kind] = row
	}
	a.liveRows = rows
}
