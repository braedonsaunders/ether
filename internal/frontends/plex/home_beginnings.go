package plex

import (
	"context"
	"slices"
	"sync"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// A row of Home that comes from a collection shows its first titles. The collection can
// have thousands, and reading all of them for each row took nearly all of the time of a
// Home. So the beginnings of all collections on the page are read together, and only a
// row that finds too few titles there reads its whole collection.

type collectionWindowSource interface {
	CollectionSelectionWindows(ctx context.Context, u *frontend.User, keys []frontend.RatingKey, limit int) (map[frontend.RatingKey]frontend.CollectionWindow, error)
}

// homeWindowTries is how many titles of a collection are read for each card, first and
// if they don't suffice: some may not be played yet, or are not for this viewer.
var homeWindowTries = []int{3, 30}

type homeWindowsKey struct{}

type homeWindows struct {
	mu    sync.Mutex
	rows  map[homeWindowRow]bool // to be read
	pages map[homeWindowRow]homeWindow
}

// homeWindowRow is a row: a collection of films and series has one of each in their
// libraries.
type homeWindowRow struct {
	key   frontend.RatingKey
	media frontend.MediaType
}

type homeWindow struct {
	titles []frontend.Title // one more than the row shows, if there is one
	whole  bool             // there are no more
	enough bool
}

func withHomeWindows(ctx context.Context) context.Context {
	return context.WithValue(ctx, homeWindowsKey{}, &homeWindows{rows: map[homeWindowRow]bool{}, pages: map[homeWindowRow]homeWindow{}})
}

// noteHomeCollections names rows of the page before the first of them is read.
func noteHomeCollections(ctx context.Context, hubs []frontend.Hub) {
	w, ok := ctx.Value(homeWindowsKey{}).(*homeWindows)
	if !ok {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, h := range hubs {
		if h.Key.Kind() == frontend.KindSmart && !h.Key.IsEphemeral() {
			w.rows[homeWindowRow{h.Key, h.Type}] = true
		}
	}
}

// homeWindow returns the first titles of a collection that the viewer may open, one more
// than the row shows. ok is false when they can't be told without the whole collection.
func (s *Server) homeWindow(ctx context.Context, pr *Request, h frontend.Hub, visible int) (page homeWindow, ok bool) {
	w, _ := ctx.Value(homeWindowsKey{}).(*homeWindows)
	source, able := s.collections().(collectionWindowSource)
	if w == nil || !able || visible <= 0 || h.Key.Kind() != frontend.KindSmart || h.Key.IsEphemeral() {
		return homeWindow{}, false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	row := homeWindowRow{h.Key, h.Type}
	if page, read := w.pages[row]; read {
		return page, page.enough
	}
	w.rows[row] = true
	ctx = withStoredPolicy(ctx)
	for _, times := range homeWindowTries {
		if len(w.rows) == 0 {
			break
		}
		var keys []frontend.RatingKey
		for row := range w.rows {
			if !slices.Contains(keys, row.key) {
				keys = append(keys, row.key)
			}
		}
		windows, err := source.CollectionSelectionWindows(ctx, pr.User, keys, times*(visible+1))
		if err != nil {
			s.log.DebugContext(ctx, "the beginnings of the collections on Home could not be read", "err", err)
			return homeWindow{}, false
		}
		s.admitHomeWindows(ctx, pr, w, windows, visible+1)
		if ctx.Err() != nil {
			return homeWindow{}, false
		}
	}
	for row := range w.rows { // they read their whole collection
		w.pages[row] = homeWindow{}
	}
	clear(w.rows)
	page = w.pages[row]
	return page, page.enough
}

// admitHomeWindows keeps what the viewer may open, as the list of a collection does, and
// takes the rows that have enough off the list.
func (s *Server) admitHomeWindows(ctx context.Context, pr *Request, w *homeWindows, windows map[frontend.RatingKey]frontend.CollectionWindow, want int) {
	var titles []frontend.Title
	seen := map[frontend.RatingKey]bool{}
	for _, window := range windows {
		for _, title := range window.Items {
			if !seen[title.Key] {
				seen[title.Key] = true
				titles = append(titles, title)
			}
		}
	}
	allowed := make(map[frontend.RatingKey]frontend.Title, len(titles))
	for _, title := range s.openableTitles(ctx, pr.User, titles, false) {
		allowed[title.Key] = title
	}
	if ctx.Err() != nil {
		return
	}
	var pages []homeWindowRow
	var shown []frontend.Title
	clear(seen)
	for row := range w.rows {
		window, read := windows[row.key]
		if !read {
			w.pages[row] = homeWindow{}
			delete(w.rows, row)
			continue
		}
		page := homeWindow{whole: window.Whole}
		for _, title := range window.Items {
			title, ok := allowed[title.Key]
			if !ok || row.media != "" && title.Type != row.media {
				continue
			}
			if len(page.titles) == want {
				page.whole = false
				break
			}
			page.titles = append(page.titles, title)
		}
		if page.enough = page.whole || len(page.titles) == want; !page.enough {
			continue
		}
		w.pages[row] = page
		delete(w.rows, row)
		pages = append(pages, row)
		for _, title := range page.titles {
			if !seen[title.Key] {
				seen[title.Key] = true
				shown = append(shown, title)
			}
		}
	}
	if len(shown) == 0 {
		return
	}
	// The cards need more than the choice did.
	full, err := s.collectionSelectionDetails(ctx, pages[0].key, shown)
	if err != nil {
		return
	}
	details := make(map[frontend.RatingKey]frontend.Title, len(full))
	for _, title := range full {
		details[title.Key] = title
	}
	for _, row := range pages {
		for i, title := range w.pages[row].titles {
			if full, ok := details[title.Key]; ok {
				w.pages[row].titles[i] = full
			}
		}
	}
}
