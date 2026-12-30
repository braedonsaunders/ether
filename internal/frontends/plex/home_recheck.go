package plex

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/sync/errgroup"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// A viewer with limits may lose a title with any change to any title, release or
// library, and on a server at work there is one every few seconds. Their Home is
// not built again for that: the titles it shows are asked for once more, all in
// one batch, with the limits and the libraries that hold now. If they may see all
// of them, it is still theirs.

// homeShows is what a screen shows that somebody may not be allowed to see.
type homeShows struct {
	titles      []frontend.RatingKey
	collections map[frontend.RatingKey]string   // their own names, which a row need not have
	cards       map[frontend.RatingKey][]string // the cards that show it: a title, a show with its episodes, a collection
	named       map[frontend.RatingKey][]string // the rows whose name may tell it
	live        []homeAiring
	liveRows    []string             // the rows they are on
	events      []string             // the cards of upcoming events
	stored      []frontend.RatingKey // the cards that can be deleted
	playable    []frontend.RatingKey // the cards that could be played when it was built
	upNext      bool                 // the row of the next episodes is there
	// unknown are the rows of which it cannot be told, such as one whose name was
	// written by an AI model.
	unknown []string
	// collected is set once all of this is filled in. Nothing is known without it.
	collected bool
}

// unknownCollection is no collection's name, so nothing of this one passes a check.
const unknownCollection = "\x00"

// homeAiring records the channel, programme start (zero without a guide)
// and expiry of the programme or placeholder.
type homeAiring struct {
	channel    string
	start, end int64
	card       string // its rating key
	row        string // the row it is on
}

// rowsOver returns whether a Live TV row has nothing left once these cards are gone.
func (h homeShows) rowsOver(cards []string) bool {
	return slices.ContainsFunc(h.liveRows, func(id string) bool {
		on := slices.DeleteFunc(slices.Clone(h.live), func(airing homeAiring) bool { return airing.row != id })
		return len(on) > 0 && !slices.ContainsFunc(on, func(airing homeAiring) bool { return !slices.Contains(cards, airing.card) })
	})
}

// keysOf finds the titles and collections that an identifier or a path names. Only
// a whole part counts: a token in a link can have as many digits in a row.
func keysOf(of string) (keys []frontend.RatingKey) {
	path, _, _ := strings.Cut(of, "?")
	for _, part := range strings.FieldsFunc(path, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if key, err := frontend.ParseRatingKey(part); err == nil {
			keys = append(keys, key)
		}
	}
	return keys
}

// size is about what it takes in memory.
func (h *homeShows) size() int64 {
	const slice, entry = 24, 64
	n := 8 * (len(h.titles) + len(h.stored) + len(h.playable))
	for _, name := range h.collections {
		n += entry + len(name)
	}
	for _, names := range []map[frontend.RatingKey][]string{h.cards, h.named} {
		for _, of := range names {
			n += entry + slice
			for _, name := range of {
				n += slice + len(name)
			}
		}
	}
	for _, airing := range h.live {
		n += entry + len(airing.channel) + len(airing.card)
	}
	for _, card := range h.events {
		n += slice + len(card)
	}
	return int64(n)
}

// isTitleKey tells titles from collections, playlists and channels.
func isTitleKey(key frontend.RatingKey) bool {
	switch key.Kind() {
	case frontend.KindMovie, frontend.KindShow, frontend.KindSeason, frontend.KindEpisode, frontend.KindLocal:
		return true
	}
	return false
}

// add notes a title or collection that a card shows, or the name of the row.
func (h *homeShows) add(key frontend.RatingKey, row, card string) {
	switch kind := key.Kind(); {
	case key == 0 || kind == frontend.KindPlaylist: // the viewer's own
		return
	case kind == frontend.KindCollection || kind == frontend.KindSmart:
		if h.collections == nil {
			h.collections = map[frontend.RatingKey]string{}
		}
		h.collections[key] = ""
	case !isTitleKey(key):
		h.unknown = append(h.unknown, row)
		return
	case h.cards[key] == nil && h.named[key] == nil:
		h.titles = append(h.titles, key)
	}
	where, name := &h.cards, card
	if card == "" {
		where, name = &h.named, row
	}
	if *where == nil {
		*where = map[frontend.RatingKey][]string{}
	}
	if !slices.Contains((*where)[key], name) {
		(*where)[key] = append((*where)[key], name)
	}
}

func (s *Server) liveHomeRow(row model.Hub) bool {
	return strings.HasPrefix(row.Context, "hub.livetv.") || strings.HasPrefix(row.Key, liveProviderPath) || row.HubIdentifier == liveHomeHubID
}

// addRow notes what one row shows: its cards, the shows of its episodes, the
// collection it comes from and the titles its name may tell ("Because You Watched
// …"). The identifier of such a row has their keys.
func (h *homeShows) addRow(s *Server, row model.Hub, source frontend.Hub) {
	id := row.HubIdentifier
	if rowHubID(id) == frontend.UpcomingEvents {
		for _, item := range row.Metadata {
			h.events = append(h.events, item.RatingKey)
		}
		return
	}
	if s.liveHomeRow(row) {
		h.liveRows = append(h.liveRows, id)
		for _, item := range row.Metadata {
			if item.LiveChannel == "" {
				h.unknown = append(h.unknown, id)
			}
			h.live = append(h.live, homeAiring{item.LiveChannel, item.LiveStart, item.LiveEnd, item.RatingKey, id})
		}
		return
	}
	if strings.Contains(id, "llm.") || strings.Contains(source.ID, "llm.") || len(row.Directory) > 0 {
		h.unknown = append(h.unknown, id)
	}
	h.upNext = h.upNext || upNextRow(id)
	h.add(source.Key, id, "")
	for _, of := range []string{id, source.ID, row.Key} {
		for _, key := range keysOf(of) {
			h.add(key, id, "")
		}
	}
	for _, item := range row.Metadata {
		if item.Type == "playlist" {
			continue // the viewer's own
		}
		key, err := frontend.ParseRatingKey(item.RatingKey)
		if err != nil {
			h.unknown = append(h.unknown, id)
			continue
		}
		h.add(key, id, item.RatingKey)
		if isTitleKey(key) {
			h.stored = append(h.stored, key)
		}
		for _, parent := range []string{item.ParentRatingKey, item.GrandparentRatingKey} {
			if key, err := frontend.ParseRatingKey(parent); err == nil {
				h.add(key, id, item.RatingKey)
			}
		}
	}
}

func (s *Server) homeScreenShows(mc *model.MediaContainer, served map[string]frontend.Hub) (all homeShows) {
	for _, row := range mc.Hub {
		all.addRow(s, row, served[row.HubIdentifier])
	}
	return all
}

// collectHomeShows lists what a finished screen shows, for the checks before it is
// shown again. The names of collections matter only to a viewer with limits.
func (s *Server) collectHomeShows(ctx context.Context, u *frontend.User, mc *model.MediaContainer, served map[string]frontend.Hub, limited bool) homeShows {
	shows := s.homeScreenShows(mc, served)
	if limited {
		headers := s.collectionHeaders(ctx, u, shows.collections)
		for key := range shows.collections {
			if c, there := headers[key]; there && s.visibilityCtx(ctx).CollectionAllowed(u, &c) {
				shows.collections[key] = c.Title
				continue
			}
			c, err := s.collectionRaw(ctx, u, key)
			if err != nil || c == nil {
				shows.unknown = append(shows.unknown, "collection "+key.String())
				shows.collections[key] = unknownCollection
				continue
			}
			shows.collections[key] = c.Title
		}
	}
	// A row can have titles that are stored nowhere.
	stored, err := s.storedTitles(ctx, shows.stored)
	shows.stored = slices.DeleteFunc(shows.stored, func(key frontend.RatingKey) bool { return err == nil && !stored[key] })
	shows.collected = err == nil
	if !limited {
		cards := slices.Clone(shows.stored)
		for _, key := range shows.titles {
			if s.isExpKindKey(key) {
				cards = append(cards, key)
			}
		}
		playable, err := s.availableHomeTitles(ctx, u, cards)
		for _, key := range cards {
			if err == nil && playable[key] && !slices.Contains(shows.playable, key) {
				shows.playable = append(shows.playable, key)
			}
		}
		shows.collected = shows.collected && err == nil
	}
	return shows
}

// availableHomeTitles reads titles again and returns those that can be played now.
func (s *Server) availableHomeTitles(ctx context.Context, u *frontend.User, keys []frontend.RatingKey) (map[frontend.RatingKey]bool, error) {
	ctx = s.withoutShowCounts(withStoredPolicy(s.exp().NoProviderWait(ctx)))
	stored, available, err := s.pluginHomeTitles(ctx, u, keys)
	if err != nil || len(stored) == 0 {
		return available, err
	}
	rows, err := s.judgedTitles(ctx, stored)
	if err != nil {
		return nil, err
	}
	playable := make(map[frontend.RatingKey]bool, len(rows))
	for _, title := range s.visibilityCtx(ctx).Available(ctx, u, slices.Collect(maps.Values(rows))) {
		playable[title.Key] = true
	}
	for key, title := range rows { // a merged title answers under the key asked for
		available[key] = playable[title.Key]
	}
	return available, ctx.Err()
}

// judgedTitles reads titles for a check of what somebody may see or play now.
func (s *Server) judgedTitles(ctx context.Context, keys []frontend.RatingKey) (map[frontend.RatingKey]frontend.Title, error) {
	switch reader := s.catalog().(type) {
	case frontend.JudgedTitleReader:
		return reader.JudgedTitles(ctx, keys)
	case frontend.CachedTitleBatchReader:
		return reader.CachedGetMany(ctx, keys)
	}
	return nil, frontend.ErrNotAvailable
}

// withoutShowCounts leaves the episodes of a series uncounted in the titles read with
// it. No rule asks how many there are, and to tell it for the series of one Home is most
// of what a check of it reads.
func (s *Server) withoutShowCounts(ctx context.Context) context.Context {
	if reader, ok := s.catalog().(frontend.SearchShowCountsCatalog); ok {
		ctx, _ = reader.DeferSearchShowCounts(ctx)
	}
	return ctx
}

// pluginHomeTitles tells for each title of a plugin whether the viewer may see it now,
// and returns the other keys.
func (s *Server) pluginHomeTitles(ctx context.Context, u *frontend.User, keys []frontend.RatingKey) (others []frontend.RatingKey, allowed map[frontend.RatingKey]bool, err error) {
	allowed = make(map[frontend.RatingKey]bool, len(keys))
	var plugin []frontend.RatingKey
	for _, key := range keys {
		if s.isExpKindKey(key) {
			plugin = append(plugin, key)
		} else {
			others = append(others, key)
		}
	}
	if len(plugin) == 0 {
		return others, allowed, nil
	}
	reader, ok := s.exp().(frontend.TitleBatchReader)
	if !ok {
		return nil, nil, frontend.ErrNotAvailable
	}
	titles, err := reader.BatchTitles(ctx, u, plugin)
	for i := range titles {
		allowed[titles[i].Key] = s.canSeePluginTitle(ctx, u, &titles[i])
	}
	return others, allowed, err
}

func (s *Server) storedTitles(ctx context.Context, keys []frontend.RatingKey) (map[frontend.RatingKey]bool, error) {
	reader, ok := s.catalog().(frontend.StoredTitleKeys)
	if !ok {
		return nil, frontend.ErrNotAvailable
	}
	return reader.StoredTitleKeys(ctx, keys)
}

const (
	// homeStoredTime is how long after the question a stored screen is shown at the
	// latest to a viewer who may see all its titles. Rows that have to be new and are
	// not ready by then are the last ones.
	homeStoredTime = 2500 * time.Millisecond
	// homeTitlesTime is how long that viewer waits to be told which titles are gone.
	// On a slow disk that is hundreds of reads right after a start. What was not told by
	// then stays as it is this once, and a new screen is built behind it.
	homeTitlesTime = 500 * time.Millisecond
	// homeRowsAtOnce is how many rows of a saved screen are checked together after the first,
	// which is alone. What has been checked can be shown when the time is over.
	homeRowsAtOnce = 3
	// homeRightsAgain is how long a check may take before what holds is compared once more.
	homeRightsAgain = time.Second
	// homeUnchecked is how long nobody asks whether the titles are still there,
	// for a viewer who may see them all.
	homeUnchecked = 6 * time.Hour
)

// shownNow returns what of a stored screen may be shown now, or nil when that is
// nothing. Its rights are those of now (homeEntry.use). Titles that are gone, or that a
// viewer with limits may not see any more, and programmes that are over are not on it,
// and once the viewer has watched something, Continue Watching and Up Next are new, as
// are the Live TV rows once a programme on them is over. If they are not ready in time,
// the last ones stay, checked like every other row: one episode behind is better than a
// row that is missing.
func (s *Server) shownNow(r *http.Request, pr *Request, e *homeEntry, now homeStamp) *homeEntry {
	limited := now.titles != "" && !e.saved || e.hard.moved(now)
	whole := homeCutAfter
	if end, ok := r.Context().Deadline(); ok {
		whole = homeWholeWithin(time.Until(end))
	}
	left := min(whole, homeStoredTime)
	if at, ok := r.Context().Value(pluginHomeDeadlineKey{}).(time.Time); ok {
		left = min(left, time.Until(at.Add(homeStoredTime-pluginShelfHomeWait)))
	}
	rowsCtx, cancelRows := context.WithTimeout(r.Context(), left)
	defer cancelRows()
	liveCtx, cancelLive := context.WithTimeout(r.Context(), whole)
	defer cancelLive()
	ctx := rowsCtx
	if limited {
		// Nobody sees more than they may because a disk is slow. The check goes on
		// beside the build of the new screen, which is always the longer of the two.
		if told := s.homeTold(e, now); len(told.titles) > 0 {
			// Some of it is known, and the new screen reads the same titles behind it.
			whole = min(whole, homeStoredTime)
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(r.Context(), whole)
		defer cancel()
	}
	type newRows struct {
		of    func(id string) bool
		rows  []encodedRow
		ready bool
	}
	fresh := make(chan newRows, 3)
	building := 0
	build := func(rowsCtx context.Context, want func(id string) bool) {
		building++
		s.wg.Go(func() {
			for {
				rows, err := s.freshRows(r.WithContext(rowsCtx), e, want)
				if errors.Is(err, errHomeRowsPending) {
					select {
					case <-time.After(homeCheckPatience / 2):
						continue
					case <-rowsCtx.Done():
					}
				}
				if err != nil {
					s.log.DebugContext(ctx, "a row of a stored Plex Home could not be built", "err", err)
				}
				fresh <- newRows{want, rows, err == nil}
				return
			}
		})
	}
	changed := changedHomeInputs(e.hard, now, e.pluginItems)
	if changedAny(changed, watchedInputs) {
		build(rowsCtx, continueRow)
		if e.shows.upNext {
			build(rowsCtx, upNextRow)
		}
	}
	// The screen itself knows when a programme on it is over. New rows for it take as
	// long as the check does.
	live := func(id string) bool { return id == liveRowsID || slices.Contains(e.shows.liveRows, id) }
	clock := s.now().Unix()
	ended := slices.ContainsFunc(e.shows.live, func(airing homeAiring) bool { return airing.end > 0 && airing.end <= clock })
	if ended {
		build(liveCtx, live)
	}
	began := time.Now()
	cut, over, ok := s.cutNow(ctx, pr, e, now, limited, e.saved || changedAny(changed, lossHomeInputs))
	if !ok {
		return nil
	}
	if limited && time.Since(began) > homeRightsAgain {
		// What the viewer may see can have changed since it was asked for.
		fresh := reqmemo.Detach(r.Context())
		rev, _, err := s.homePageRevision(fresh, pr.User)
		if err != nil {
			return nil
		}
		if hard := s.homeResponseStamps(fresh, pr, rev, e.route); hard.rights != now.rights || hard.access != now.access {
			return nil
		}
	}
	if cut.short { // its time is over, and some of that for the answer is left
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(r.Context(), homeCutBefore/4)
		defer cancel()
	}
	if slices.Contains(changed, "layout") && savesHome(e.route) {
		// The owner may have taken rows off it, or changed what they show.
		if off, rows := s.offLayout(ctx, pr, e), cut.rows; len(off) > 0 {
			cut.rows = func(id string) bool { return off[id] || rows != nil && rows(id) }
		}
	}
	if over && !ended {
		build(liveCtx, live)
	}
	var replaced []func(id string) bool
	missing := over || ended // new Live TV rows, although none is left of an old one
	limit := rowsCtx.Done()
	for ; building > 0; building-- {
		select {
		case done := <-fresh:
			// A page may be made without Live TV rows. What is still on stays then.
			if done.of(liveRowsID) {
				missing = !done.ready
			}
			if done.ready && (!done.of(liveRowsID) || len(done.rows) > 0) {
				cut.fresh = append(cut.fresh, done.rows...)
				replaced = append(replaced, done.of)
			}
			continue
		case <-limit:
		}
		// The old rows of the others stay. A Live TV row whose programmes are all over
		// would be missing, and nobody gets it before Home is opened again.
		if missing = missing && e.shows.rowsOver(cut.cards); !missing || limit == liveCtx.Done() {
			break
		}
		limit = liveCtx.Done()
		building++
	}
	missing = missing && e.shows.rowsOver(cut.cards)
	if r.Context().Err() != nil {
		return nil
	}
	if rows := cut.rows; len(replaced) > 0 {
		cut.rows = func(id string) bool {
			return rows != nil && rows(id) || slices.ContainsFunc(replaced, func(of func(string) bool) bool { return of(id) })
		}
	}
	shown := &homeEntry{untold: cut.untold, body: e.body, gz: e.gz, offset: e.offset, total: e.total, partial: e.partial || missing || cut.short,
		impressions: e.impressions, warm: e.warm, section: e.section}
	if len(cut.cards) == 0 && cut.rows == nil {
		shown.posterAwards = e.posterAwards
		return shown
	}
	body, went, err := cutHome(e.body, pr.Format, cut)
	if err != nil || body == nil {
		s.log.DebugContext(ctx, "nothing of the stored Plex Home can be shown", "err", err)
		return nil
	}
	shown.body, shown.gz, shown.impressions = body, gzipBody(body), impressionsWithout(e.impressions, went, cut.cards)
	return shown
}

// impressionsWithout leaves out the rows that went and the cards that were cut.
func impressionsWithout(all []homeImpression, went map[string]bool, cards []string) (left []homeImpression) {
	for _, row := range all {
		if slices.ContainsFunc(slices.Collect(maps.Keys(went)), func(id string) bool {
			return rowHubID(id) == row.id || id == movedContinueHubID && row.id == "home.continue"
		}) {
			continue
		}
		row.keys = slices.DeleteFunc(slices.Clone(row.keys), func(key frontend.RatingKey) bool { return slices.Contains(cards, key.String()) })
		left = append(left, row)
	}
	return left
}

// cutNow asks for what is on a stored screen again and says what has to go: for a
// viewer with limits everything that is not theirs now, for anybody else what was
// deleted from an old one, and with loss what cannot be played any more. A row whose
// name may tell of such a title goes with it. over reports programmes that ended.
func (s *Server) cutNow(ctx context.Context, pr *Request, e *homeEntry, now homeStamp, limited, loss bool) (cut homeCut, over, ok bool) {
	ctx = reqmemo.With(reqmemo.Detach(ctx))
	// Whatever cannot be told is forbidden to a viewer with limits. For anybody else
	// the worst is one more opening with the card of a title that is gone.
	unread := func(err error) (homeCut, bool, bool) {
		s.log.DebugContext(ctx, "stored Plex Home could not be checked", "err", err)
		return homeCut{}, false, false
	}
	cards, rows := map[string]bool{}, map[string]bool{}
	leave := func(key frontend.RatingKey) {
		for _, card := range e.shows.cards[key] {
			cards[card] = true
		}
		for _, id := range e.shows.named[key] {
			rows[id] = true
		}
	}
	old := e.saved || time.Since(e.builtAt) > homeUnchecked
	// On a cold disk each of these takes a second or more, and somebody waits.
	var titles, airings sync.WaitGroup
	var ended []homeAiring
	var read bool
	airingsCtx := ctx
	airings.Go(func() {
		ended, read = s.airingsOver(airingsCtx, pr.User, e.shows.live)
		read = read && airingsCtx.Err() == nil
	})
	defer airings.Wait()
	if !limited {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, homeTitlesTime)
		defer cancel()
	}
	switch {
	case limited:
		var err error
		var late []string
		told := s.homeTold(e, now)
		var allowed map[frontend.RatingKey]bool
		titles.Go(func() { allowed, late, err = s.checkedHomeTitles(ctx, pr, e, told.titles) })
		var collections errgroup.Group
		collections.SetLimit(4)
		theirs := make(map[frontend.RatingKey]*bool, len(e.shows.collections))
		headers := s.collectionHeaders(ctx, pr.User, e.shows.collections)
		for key, name := range e.shows.collections {
			ok := new(bool)
			if theirs[key] = ok; told.collections[key] {
				*ok = true
				continue
			}
			collections.Go(func() error {
				var read *frontend.Collection
				if c, there := headers[key]; there {
					read = &c
				}
				*ok = s.allowedCollection(ctx, pr.User, key, name, read) && ctx.Err() == nil
				return nil
			})
		}
		titles.Wait()
		_ = collections.Wait()
		if err != nil {
			return unread(err)
		}
		for _, id := range late {
			rows[id] = true
		}
		for _, key := range e.shows.titles {
			if !allowed[key] {
				leave(key)
			}
		}
		for key, ok := range theirs {
			if !*ok {
				leave(key)
			}
			told.collections[key] = *ok
		}
		told.titles = allowed
		s.keepHomeTold(e, told)
		for _, id := range e.shows.unknown {
			rows[id] = true
		}
	default:
		// A title that is gone can't be played either, so each is asked for once.
		gone := func(keys []frontend.RatingKey, there map[frontend.RatingKey]bool, err error) {
			if err != nil {
				unread(err)
				cut.untold = true
				return
			}
			for _, key := range keys {
				if !there[key] {
					cards[key.String()] = true
				}
			}
		}
		rest := e.shows.stored
		if loss {
			playable, err := s.availableHomeTitles(ctx, pr.User, e.shows.playable)
			gone(e.shows.playable, playable, err)
			rest = slices.DeleteFunc(slices.Clone(rest), func(key frontend.RatingKey) bool { return slices.Contains(e.shows.playable, key) })
		}
		if !old {
			break
		}
		if len(rest) > 0 {
			stored, err := s.storedTitles(ctx, rest)
			gone(rest, stored, err)
		}
		headers := s.collectionHeaders(ctx, pr.User, e.shows.collections)
		for key := range e.shows.collections {
			if _, there := headers[key]; there {
				continue
			}
			c, err := s.collectionRaw(ctx, pr.User, key)
			switch {
			case c != nil:
			case err == nil || errors.Is(err, frontend.ErrNotFound):
				leave(key)
			default:
				cut.untold = true
			}
		}
	}
	airings.Wait()
	if !read && (limited || old) {
		ended = e.shows.live
	}
	// What could not be asked in time goes.
	cut.short = limited && e.saved && errors.Is(ctx.Err(), context.DeadlineExceeded)
	for _, airing := range ended {
		switch {
		case airing.card != "":
			cards[airing.card] = true
		case cut.short && airing.row != "":
			rows[airing.row] = true
		case limited:
			return unread(nil)
		}
	}
	for _, card := range e.shows.events {
		if !s.eventStillUpcoming(ctx, pr.User, card) {
			cards[card] = true
		}
	}
	cut.cards = slices.Collect(maps.Keys(cards))
	if len(rows) > 0 {
		cut.rows = func(id string) bool { return rows[id] }
	}
	s.log.DebugContext(ctx, "stored Plex Home was checked", "cards", len(cards), "rows", len(rows), "over", len(ended), "in time", !cut.short)
	return cut, read && len(ended) > 0, !limited || cut.short || ctx.Err() == nil
}

// homeTold is what a check of a saved screen was told of its titles and collections, with
// what held then. Not everything that can change it is counted there, so it is good for a
// minute.
type homeTold struct {
	when        string
	since       time.Time
	titles      map[frontend.RatingKey]bool // whether the viewer may see it
	collections map[frontend.RatingKey]bool // likewise, or it was not told in time
}

// homeTold returns what is known of a screen from before the start, to be added to.
func (s *Server) homeTold(e *homeEntry, now homeStamp) homeTold {
	told := homeTold{strings.Join([]string{now.rights, now.access, now.titles}, "\x1e"), time.Now(), map[frontend.RatingKey]bool{}, map[frontend.RatingKey]bool{}}
	c := s.homeCache()
	c.mu.Lock()
	defer c.mu.Unlock()
	if last := e.told; e.saved && last.when == told.when && told.since.Sub(last.since) < time.Minute {
		told.since, told.titles, told.collections = last.since, maps.Clone(last.titles), maps.Clone(last.collections)
	}
	return told
}

func (s *Server) keepHomeTold(e *homeEntry, told homeTold) {
	if !e.saved {
		return
	}
	told.titles, told.collections = maps.Clone(told.titles), maps.Clone(told.collections)
	c := s.homeCache()
	c.mu.Lock()
	defer c.mu.Unlock()
	e.told = told
}

// checkedHomeTitles is allowedHomeTitles for a stored screen. One of before the start is
// checked from its first row on, because nothing of it is in memory yet. The rows whose
// titles could not all be asked for in time are late, and the next check begins with them:
// it adds to told. It is an error when no row could be.
func (s *Server) checkedHomeTitles(ctx context.Context, pr *Request, e *homeEntry, told map[frontend.RatingKey]bool) (allowed map[frontend.RatingKey]bool, late []string, err error) {
	if !e.saved {
		allowed, err = s.allowedHomeTitles(ctx, pr, e.shows.titles)
		return allowed, nil, err
	}
	rows, err := e.shows.byRow(e.body, pr.Format)
	if err != nil {
		return nil, nil, err
	}
	atOnce := homeRowsAtOnce
	if len(told) > 0 {
		atOnce = 1 // there is only a moment
	}
	for from, to := 0, 1; from < len(rows); from, to = to, to+atOnce {
		var keys []frontend.RatingKey
		for _, row := range rows[from:min(to, len(rows))] {
			for _, key := range row.titles {
				if _, asked := told[key]; !asked && !slices.Contains(keys, key) {
					keys = append(keys, key)
				}
			}
		}
		if len(keys) == 0 {
			continue
		}
		theirs, err := s.allowedHomeTitles(ctx, pr, keys)
		if err = errors.Join(err, ctx.Err()); err != nil {
			if len(told) == 0 || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, nil, err
			}
			break
		}
		for _, key := range keys {
			told[key] = theirs[key]
		}
	}
	for _, row := range rows {
		if slices.ContainsFunc(row.titles, func(key frontend.RatingKey) bool { _, asked := told[key]; return !asked }) {
			late = append(late, row.id)
		}
	}
	return told, late, nil
}

// homeRowTitles are the titles that a row shows, or that its name may tell.
type homeRowTitles struct {
	id     string
	titles []frontend.RatingKey
}

// byRow sorts the titles by the rows of the screen, in their order.
func (h *homeShows) byRow(body []byte, format model.Format) (rows []homeRowTitles, err error) {
	of, named := map[string][]frontend.RatingKey{}, map[string][]frontend.RatingKey{}
	for _, key := range h.titles {
		for _, card := range h.cards[key] {
			of[card] = append(of[card], key)
		}
		for _, id := range h.named[key] {
			named[id] = append(named[id], key)
		}
	}
	encoded, err := encodedRows(body, format)
	if err != nil {
		return nil, err
	}
	for _, row := range encoded {
		cards, err := rowCards(row.raw, format)
		if err != nil {
			return nil, err
		}
		titles := slices.Clone(named[row.id])
		for _, card := range cards {
			titles = append(titles, of[card]...)
		}
		rows = append(rows, homeRowTitles{row.id, titles})
	}
	return rows, nil
}

// airingsOver returns the airings that are over, or that the viewer may not see
// with the limits that hold now. ok is false when that cannot be told.
func (s *Server) airingsOver(ctx context.Context, u *frontend.User, airings []homeAiring) (over []homeAiring, ok bool) {
	if len(airings) == 0 {
		return nil, true
	}
	source, ok := s.svc().liveTV.(frontend.LiveOnNow)
	if !ok || !s.liveTVEnabled() {
		return nil, false
	}
	var ids []string
	for _, airing := range airings {
		if !slices.Contains(ids, airing.channel) {
			ids = append(ids, airing.channel)
		}
	}
	channels, programmes, err := source.LiveOnNow(ctx, u, s.now(), ids)
	if err != nil {
		return nil, false
	}
	on := map[string]int64{}
	for _, c := range channels {
		on[c.ID] = 0
	}
	for _, p := range programmes {
		if now := s.now(); p.ID != "" && !p.Start.After(now) && p.End.After(now) {
			on[p.ChannelID] = p.Start.Unix()
		}
	}
	for _, airing := range airings {
		if start, theirs := on[airing.channel]; !theirs || start != airing.start {
			over = append(over, airing)
		}
	}
	return over, true
}

// collectionHeaders reads the names of the collections that the viewer may see, all at once.
// Each of them can hold thousands of titles, which need not be read for that: those on the
// screen are asked for themselves. One that is not among them has to be read.
func (s *Server) collectionHeaders(ctx context.Context, u *frontend.User, names map[frontend.RatingKey]string) map[frontend.RatingKey]frontend.Collection {
	source, ok := s.collections().(frontend.CollectionNamer)
	if !ok || len(names) == 0 {
		return nil
	}
	headers, err := source.CollectionNames(ctx, u, slices.Collect(maps.Keys(names)))
	if err != nil {
		return nil
	}
	return headers
}

// allowedCollection reports whether the viewer may see a collection, and it still
// has the name it had. c is its header, if that is read already.
func (s *Server) allowedCollection(ctx context.Context, u *frontend.User, key frontend.RatingKey, name string, c *frontend.Collection) bool {
	var err error
	if c == nil {
		c, err = s.collectionRaw(ctx, u, key)
	}
	if err != nil || c == nil || name != "" && c.Title != name || !s.visibilityCtx(ctx).CollectionAllowed(u, c) {
		return false
	}
	if labels, ok := s.policy().(frontend.CollectionShareLabels); ok && key.Kind() == frontend.KindSmart {
		excluded, err := labels.CollectionsExcludedByShareLabels(ctx, u, c.Type, []int64{key.TMDB()})
		return err == nil && !excluded[key.TMDB()]
	}
	return true
}

var errCardsUnread = errors.New("plex: titles could not be read")

// allowedHomeTitles reads titles again, with the limits that hold now, and
// returns those the viewer may see.
func (s *Server) allowedHomeTitles(ctx context.Context, pr *Request, keys []frontend.RatingKey) (map[frontend.RatingKey]bool, error) {
	ctx = s.withoutShowCounts(withStoredPolicy(s.exp().NoProviderWait(ctx))) // as while it was built
	stored, allowed, err := s.pluginHomeTitles(ctx, pr.User, keys)
	if err != nil {
		return nil, err
	}
	if len(stored) > 0 {
		rows, err := s.judgedTitles(ctx, stored)
		if err != nil {
			return nil, err
		}
		// That read leaves out what has a file of its own but no release yet.
		// The check below still asks whether this viewer may see it.
		if owned, ok := s.catalog().(frontend.SessionTitleCatalog); ok && len(rows) < len(stored) {
			more, err := owned.SessionTitles(ctx, slices.DeleteFunc(slices.Clone(stored), func(key frontend.RatingKey) bool {
				_, found := rows[key]
				return found
			}))
			if err != nil {
				return nil, err
			}
			rows = maps.Clone(rows)
			maps.Copy(rows, more)
		}
		keys := slices.Collect(maps.Keys(rows))
		titles := make([]frontend.Title, len(keys))
		for i, key := range keys {
			titles[i] = rows[key] // a merged title answers under the key asked for
		}
		ctx := s.withSeriesRows(s.withRatingBatch(ctx, pr.User, titles), pr.User, titles)
		if read, _ := ctx.Value(plexMetaCtxKey{}).(plexMetaBatch); read.incomplete() {
			// Nothing would be left of the screen. A new one reads it again.
			return nil, errCardsUnread
		}
		ctx = s.visibilityCtx(ctx).PrepareTitles(ctx, pr.User, titles)
		for i, key := range keys {
			allowed[key] = s.playableTitle(ctx, pr.User, &titles[i])
		}
	}
	return allowed, nil
}

// dropForbiddenNames takes out the rows that are named after a title the viewer
// may not see, such as a show they watched while they still had its library.
func (s *Server) dropForbiddenNames(ctx context.Context, pr *Request, mc *model.MediaContainer, served map[string]frontend.Hub) error {
	shows := s.homeScreenShows(mc, served)
	named := slices.DeleteFunc(slices.Collect(maps.Keys(shows.named)), func(key frontend.RatingKey) bool { return !isTitleKey(key) })
	if len(named) == 0 {
		return nil
	}
	allowed, err := s.allowedHomeTitles(ctx, pr, named)
	if err != nil {
		return err
	}
	dropRowsNamed(mc, shows, allowed)
	return ctx.Err()
}

func dropRowsNamed(mc *model.MediaContainer, shows homeShows, allowed map[frontend.RatingKey]bool) {
	forbidden := map[string]bool{}
	for key, rows := range shows.named {
		for _, id := range rows {
			forbidden[id] = forbidden[id] || isTitleKey(key) && !allowed[key]
		}
	}
	all := len(mc.Hub)
	mc.Hub = slices.DeleteFunc(mc.Hub, func(hub model.Hub) bool { return forbidden[hub.HubIdentifier] })
	if mc.Size == all {
		mc.Size = len(mc.Hub)
	}
}

// dropForbiddenTitles takes out of a finished screen what the viewer may not see
// now: cards, and rows that are named after such a title.
func (s *Server) dropForbiddenTitles(ctx context.Context, pr *Request, mc *model.MediaContainer, served map[string]frontend.Hub) error {
	shows := s.homeScreenShows(mc, served)
	allowed, err := s.allowedHomeTitles(ctx, pr, shows.titles)
	if err != nil {
		return err
	}
	dropRowsNamed(mc, shows, allowed)
	hubs := mc.Hub[:0]
	for _, hub := range mc.Hub {
		kept := slices.DeleteFunc(slices.Clone(hub.Metadata), func(item model.Metadata) bool {
			key, err := frontend.ParseRatingKey(item.RatingKey)
			judged, known := allowed[key]
			return err == nil && isTitleKey(key) && (!known || !judged)
		})
		if gone := len(hub.Metadata) - len(kept); gone > 0 {
			if len(kept) == 0 {
				continue
			}
			hub.Metadata, hub.Size = kept, len(kept)
			if hub.TotalSize != nil {
				hub.TotalSize = model.Ptr(max(*hub.TotalSize-gone, len(kept)))
			}
		}
		hubs = append(hubs, hub)
	}
	if mc.Size == len(mc.Hub) {
		mc.Size = len(hubs)
	}
	mc.Hub = hubs
	return ctx.Err()
}
