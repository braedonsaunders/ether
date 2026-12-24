package calendar

import (
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Kept is what Ether keeps, for whoever may see that. Its titles are on everybody's
// calendar whose rules allow them, beside what a viewer follows.
type Kept interface {
	// Titles are those that can have something in [from, until).
	Titles(ctx context.Context, from, until time.Time) (KeptTitles, error)
	// Words says how each of the entries stands that is wanted kept, and leaves out any
	// other.
	Words(ctx context.Context, entries []KeptEntry) (map[core.RatingKey]string, error)
}

// KeptTitles are the kept titles of a window.
type KeptTitles struct {
	Any   bool // something is kept at all
	Shows []core.RatingKey
	// Films with the one date each stands at, which can be outside the window: then the
	// film is not in it, whatever its other dates are.
	Films map[core.RatingKey]KeptDate
}

// KeptDate is a date of a film and which one it is, if that has a name.
type KeptDate struct {
	At      time.Time
	Release string
}

// The dates a kept film can stand at.
const (
	ReleaseDigital = "digital"
	ReleaseCinema  = "cinema"
)

// KeptEntry names a film, an episode, or an announced season of a show.
type KeptEntry struct {
	Key, Show core.RatingKey
	Season    int
	Episode   *core.Title // of an episode: its ids, and by whose numbers it is there
}

// keptWords are the words of entries, in their order.
func keptWords(ctx context.Context, entries []Entry, kept Kept) ([]string, error) {
	ask := make([]KeptEntry, 0, len(entries))
	keys := make([]core.RatingKey, len(entries))
	for i, e := range entries {
		key, err := core.ParseRatingKey(e.Key)
		if err != nil {
			return nil, err
		}
		keys[i] = key
		entry := KeptEntry{Key: key, Season: e.Season, Episode: e.episode}
		if e.Kind != KindMovie {
			if entry.Show, err = core.ParseRatingKey(e.Open); err != nil {
				return nil, err
			}
		}
		ask = append(ask, entry)
	}
	words, err := kept.Words(ctx, ask)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(keys))
	for i, key := range keys {
		out[i] = words[key]
	}
	return out, nil
}

// fit leaves the first most of entries, and says whether any was cut. What nobody
// follows makes room for what somebody does, and goes first if it is not wanted kept.
func fit(ctx context.Context, entries []Entry, most int, q Query, kept Kept) (out []Entry, cut bool, err error) {
	if len(entries) <= most {
		return entries, false, nil
	}
	follows := func(e Entry) bool { return !q.KeptOnly && len(e.followers) > 0 }
	if kept != nil {
		words, err := keptWords(ctx, entries, kept)
		if err != nil {
			return nil, false, err
		}
		for i, e := range entries {
			if words[i] != "" || follows(e) {
				out = append(out, e)
			}
		}
		entries = out
	}
	followed := 0
	for _, e := range entries {
		if follows(e) {
			followed++
		}
	}
	room := map[bool]int{true: min(followed, most), false: max(most-followed, 0)}
	out = make([]Entry, 0, most)
	for _, e := range entries {
		if of := follows(e); room[of] > 0 {
			room[of]--
			out = append(out, e)
		}
	}
	return out, len(out) < len(entries), nil
}

// withWords is resp with how its kept entries stand now. What is not wanted kept any
// more, or never was, as an episode the show does not want, stays only for those who
// follow it. resp is in the cache and is left as it is.
func (s *Service) withWords(ctx context.Context, resp *Response, q Query, kept Kept) (*Response, error) {
	if kept == nil || !resp.Kept {
		return resp, nil
	}
	words, err := keptWords(ctx, resp.Entries, kept)
	if err != nil {
		return nil, err
	}
	out := *resp
	out.Entries = make([]Entry, 0, len(resp.Entries))
	for i, e := range resp.Entries {
		e.Kept = words[i]
		switch listed := slices.Contains(e.Reasons, ReasonKept); {
		case e.Kept == "" && (q.KeptOnly || len(e.followers) == 0):
			continue
		case e.Kept == "" && listed:
			e.Release = ""
			e.Reasons = slices.DeleteFunc(slices.Clone(e.Reasons), func(r string) bool { return r == ReasonKept })
			e.Viewers = e.followers
			e.Watched = slices.DeleteFunc(slices.Clone(e.Watched), func(id int64) bool { return !slices.Contains(e.followers, id) })
		case e.Kept != "" && !listed: // kept since the calendar was assembled
			e.Reasons = append(slices.Clone(e.Reasons), ReasonKept)
		}
		out.Entries = append(out.Entries, e)
	}
	return &out, nil
}
