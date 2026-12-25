package keep

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// openTitlesSQL has the titles that are kept and have no ready copy, in any of their
// versions. It goes by what a title has and not by why it lacks it: without a copy, which
// has no route either; with one that is on no account, was lost or may be another
// episode's; or with a job. A job that looks for a better copy than a ready one counts
// from when it has chosen one or has an add. An episode that is not out is not kept yet.
// The last two are what will be kept soon: a show whose episodes were not listed yet, and
// what a list wants that waits for its turn or for a yes.
var openTitlesSQL = `SELECT b.title_key FROM keep_bindings b WHERE ` + currentRenumbered + `
  OR NOT EXISTS(SELECT 1 FROM keep_routes r WHERE r.hold_id=b.hold_id AND r.status IN ('` + string(RoutePresent) + `','` + string(RouteCached) + `'))
  OR EXISTS(SELECT 1 FROM keep_losses l WHERE l.keep_id=b.keep_id AND l.ended IS NULL AND l.why<>'back')
  OR EXISTS(SELECT 1 FROM keep_jobs j WHERE j.keep_id=b.keep_id AND j.title_key=b.title_key AND j.status IN ('queued','running','waiting')
   AND (j.kind<>'` + string(JobUpgrade) + `' OR j.resume_release<>'' OR EXISTS(SELECT 1 FROM keep_dispatches d WHERE d.keep_id=j.keep_id AND d.title_key=j.title_key)))
 UNION SELECT title_key FROM keep_titles WHERE scope='show' AND order_by=''
 UNION SELECT title_key FROM keep_list_titles WHERE state IN ('` + string(ListWaiting) + `','` + string(ListAsking) + `')`

// openTitles adds the films and the shows of these titles to out.
func (s *Store) openTitles(ctx context.Context, out map[core.RatingKey]bool) error {
	return s.each(ctx, openTitlesSQL, func(rows *sql.Rows) error {
		var key core.RatingKey
		err := rows.Scan(&key)
		out[rootOf(key)] = true
		return err
	})
}

// ErrNamesUnread says that not all names of a title are known yet. They are being loaded.
var ErrNamesUnread = errors.New("keep: the names of an anime are not loaded yet")

// lookedForAnew is how long the names of the titles serve a question about many items.
// One about a single item, as the last before a delete, takes those of the one before it
// and reads only what is new: to read all can take seconds.
const lookedForAnew = 10 * time.Minute

// LookedFor tells by an item's name whether it may be of a title that is kept and has no
// ready copy, or is being imported. What Keep wrote down of torrents can lack one that
// such a title would take: an account did not answer, a note gave way to another, an older
// server wrote less. An account clean-up leaves what may be of such a title alone.
//
// A name is found as the rows of feeds are (releaseparse.FeedKeys), and all that is in
// doubt counts: a name that several titles have, one without a year, one that says no title.
type LookedFor struct {
	Store *Store
	// Titles, Anime and Load are those of Feeds. Stored is a title that Titles leaves out.
	Titles func(context.Context, []core.RatingKey) ([]core.Title, error)
	Stored func(context.Context, core.RatingKey) (*core.Title, error)
	Anime  func(*core.Title) ([]string, bool)
	Load   func(*core.Title)
	// NameKey is what the names of one torrent agree in: debrid.KeepNameKey.
	NameKey func(string) string

	mu    sync.Mutex
	names rootNames
	arrs  map[int64]arrName // by the import's row, which keeps its name
}

// arrName is a title by the name that another server has for it.
type arrName struct {
	keys []string
	year int // a film's, 0 for a show
}

// anImport is what an item is known by that is of a title that is imported.
type anImport struct {
	years map[string][]int // of films by the keys of their names, 0 for any
	names map[string]bool  // NameKey of what the torrents of its copies can be called
}

// Of says it for each of the items, which go by these names.
func (l *LookedFor) Of(ctx context.Context, items []string) ([]bool, error) {
	out := make([]bool, len(items))
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.names.shows == nil || len(items) != 1 && now.Sub(l.names.namesAt) >= lookedForAnew {
		l.names, l.arrs = rootNames{}, map[int64]arrName{}
	}
	open := map[core.RatingKey]bool{}
	in, err := l.imported(ctx, open, items)
	if err == nil {
		err = l.Store.openTitles(ctx, open) // after that: an import that is done with a title leaves it kept
	}
	if err != nil {
		return nil, err
	}
	if len(open) == 0 {
		return out, nil
	}
	roots := make([]core.RatingKey, 0, len(open))
	for key := range open {
		roots = append(roots, key)
	}
	slices.Sort(roots)
	unread := false
	if err := l.names.read(ctx, &Feeds{Titles: l.titles, Anime: func(t *core.Title) ([]string, bool) {
		names, known := l.Anime(t)
		if !known {
			unread = true
			l.Load(t)
		}
		return names, known
	}}, roots, now); err != nil {
		return nil, err
	}
	if unread {
		return nil, ErrNamesUnread
	}
	for i, name := range items {
		out[i] = in.names[l.NameKey(name)] || l.is(name, in.years)
	}
	return out, ctx.Err()
}

// is reports whether an item of this name may be of one of the titles. A film's year has
// to fit, by one, unless what looks like a year belongs to the name.
func (l *LookedFor) is(name string, imported map[string][]int) bool {
	info := releaseparse.Parse(name)
	if releaseparse.SeriesTitleUnknown(info.Title) {
		return true
	}
	fits := func(names []string, year int) bool {
		return slices.ContainsFunc(names, func(key string) bool {
			return slices.ContainsFunc(l.names.names[key], func(root core.RatingKey) bool { return releaseparse.YearMatches(year, l.names.shows[root].year) }) ||
				slices.ContainsFunc(imported[key], func(of int) bool { return releaseparse.YearMatches(year, of) })
		})
	}
	year := info.Year
	info.Year = 0
	return fits(releaseparse.FeedKeys(core.Release{Info: info}), year) ||
		year > 0 && fits(releaseparse.TitleFeedKeys(core.IDs{}, []string{info.Title + " " + strconv.Itoa(year)}), 0)
}

// titles are the names of what is open. What the catalogue leaves out for the feeds is
// read by itself. What it does not know has no name.
func (l *LookedFor) titles(ctx context.Context, keys []core.RatingKey) ([]core.Title, error) {
	out, err := l.Titles(ctx, keys)
	if err != nil {
		return nil, err
	}
	have := make(map[core.RatingKey]bool, len(out))
	for _, t := range out {
		have[t.Key] = true
	}
	for _, key := range keys {
		if have[key] {
			continue
		}
		t, err := l.Stored(ctx, key)
		if errors.Is(err, core.ErrNotFound) || err == nil && t == nil {
			continue
		}
		if err != nil {
			return nil, err
		}
		of := *t
		of.Key = key // a title that was matched to another one is stored under that
		out = append(out, of)
	}
	return out, nil
}

// imported adds the titles that an import has not done with to open, and gives the names
// that the other server has for them and for their files. What an import still reads or
// looks for is not among them: there is no clean-up meanwhile (Importing).
func (l *LookedFor) imported(ctx context.Context, open map[core.RatingKey]bool, items []string) (in anImport, err error) {
	in = anImport{years: map[string][]int{}, names: map[string]bool{}}
	asked := make(map[string]bool, len(items))
	for _, name := range items {
		asked[l.NameKey(name)] = true
	}
	delete(asked, "")
	// Of one item only the rows are read that have its name somewhere.
	var one []byte
	if len(items) == 1 && len(asked) == 1 && strings.IndexFunc(items[0], func(r rune) bool { return r >= utf8.RuneSelf }) < 0 {
		if one, err = json.Marshal(l.NameKey(items[0])); err != nil {
			return in, err
		}
		one = bytes.ToLower(one[1 : len(one)-1])
	}
	var lower []byte
	err = l.Store.each(ctx, `SELECT id,title_key,detail FROM keep_imports WHERE step=?`, func(rows *sql.Rows) error {
		var id int64
		var key core.RatingKey
		var detail sql.RawBytes
		if err := rows.Scan(&id, &key, &detail); err != nil {
			return err
		}
		if key != 0 {
			open[rootOf(key)] = true
		}
		named, known := l.arrs[id]
		var t struct {
			Name   string       `json:"name"`
			Year   int          `json:"year"`
			Show   bool         `json:"show"`
			Copies []ImportCopy `json:"copies"`
		}
		if lower = lowered(lower, detail); !known || len(asked) > 0 && bytes.Contains(lower, one) {
			if json.Unmarshal(detail, &t) != nil {
				return nil // the title itself is known
			}
		}
		if !known {
			if named = (arrName{keys: releaseparse.TitleFeedKeys(core.IDs{}, []string{t.Name}), year: t.Year}); t.Show {
				named.year = 0
			}
			l.arrs[id] = named
		}
		for _, name := range named.keys {
			in.years[name] = append(in.years[name], named.year)
		}
		for _, c := range t.Copies {
			for _, name := range append([]string{c.Name}, c.names()...) {
				if name = l.NameKey(name); asked[name] {
					in.names[name] = true
				}
			}
		}
		return nil
	}, ImportMissing)
	return in, err
}

// names are what a torrent with the copy's file can be called.
func (c ImportCopy) names() (out []string) {
	for _, from := range c.From {
		out = append(out, PathNames(from)...)
	}
	return out
}

// PathNames are what a torrent can be called whose file is at p: the file itself, or any
// folder above it.
func PathNames(p string) (out []string) {
	for _, name := range strings.Split(strings.ReplaceAll(p, "\\", "/"), "/") {
		if name = strings.TrimSpace(name); name != "" && !strings.HasSuffix(name, ":") {
			out = append(out, name)
		}
	}
	slices.Reverse(out)
	return out
}
