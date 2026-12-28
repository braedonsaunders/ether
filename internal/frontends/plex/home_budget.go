package plex

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"runtime/debug"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// withPageReadValues retains earlier read facts while using the deadline of
// the phase that will consume them.
func withPageReadValues(work, source context.Context) context.Context {
	return pageReadContext{Context: work, values: context.WithoutCancel(source)}
}

type pageReadContext struct {
	context.Context
	values context.Context
}

func (c pageReadContext) Value(key any) any { return c.values.Value(key) }

// Prime candidate facts before individual shelves select membership.
func (s *Server) preloadHomeRowFacts(ctx context.Context, pr *Request, candidates []frontend.Title) context.Context {
	if loader, ok := s.catalog().(frontend.RowFactsLoader); ok && len(candidates) > 0 {
		loader.LoadRowFacts(ctx, candidates)
	}
	if len(candidates) == 0 {
		return ctx
	}
	return s.prepareHomeVisibility(ctx, pr, candidates)
}

func (s *Server) prepareHomeVisibility(ctx context.Context, pr *Request, candidates []frontend.Title) context.Context {
	if policy, ok := s.policy().(frontend.VisibilityEvidencePreparer); ok && len(candidates) > 0 {
		ctx = policy.PrepareVisibilityEvidence(ctx, pr.User, candidates)
	}
	// Each shelf checks its cards against Local folders libraries. Read
	// that admission for every shelf's candidates at once.
	return s.visibilityCtx(ctx).PrepareLocalMovies(ctx, pr.User, candidates)
}

func (s *Server) prepareHomeHub(ctx context.Context, pr *Request, hs hubSpec, hc hubCtx, vis frontend.Visibility) hubRender {
	page := s.prepareHub(ctx, pr, hs, hc, vis)
	if page.paint == nil {
		page.paint = func(context.Context) model.Hub { return model.Hub{} }
	}
	return page
}

// Variant rendering records errors on the request for ordinary metadata
// pages. A failed shelf must leave its siblings' request state usable.
func readPaintedHomeHub(ctx context.Context, pr *Request, paint func(context.Context) model.Hub) (row model.Hub) {
	if !buildingHomeScreen(ctx) {
		return paint(ctx)
	}
	previous := pr.versionErr
	defer func() {
		pr.versionErr = previous
		if v := recover(); v != nil {
			slog.ErrorContext(ctx, "Plex Home row panicked", "panic", v, "stack", string(debug.Stack()))
			homeRowLeftOut(ctx, 0)
			row = model.Hub{}
		}
	}()
	row = paint(ctx)
	if pr.versionErr != nil {
		homeRowLeftOut(ctx, 0)
		return model.Hub{}
	}
	return row
}

// paintHomePages paints pages that share their reads. Those that are late may be left
// out, each by itself: one that hangs does not keep the others.
func (s *Server) paintHomePages(ctx context.Context, pr *Request, pages []hubRender, late map[int]*homeLateRow) []model.Hub {
	if !buildingHomeScreen(ctx) {
		return s.paintHubPages(ctx, pr, pages)
	}
	ctx, batch := s.prepareHubPages(ctx, pr, pages)
	rows := make([]model.Hub, len(pages))
	slotsByRow := make([]slotMediaPage, len(pages))
	var refs []frontend.VariantRef
	painted := map[*homeLateRow]bool{} // to its end
	for i := range pages {
		row := late[i]
		if row != nil {
			if len(painted) == 0 {
				homeRowsPainted(ctx)
				for _, row := range late {
					row.goOn()
				}
			}
			painted[row] = false
		}
		rows[i] = readPaintedHomeHub(row.context(ctx), pr, func(ctx context.Context) model.Hub {
			rowBatch := batch
			rowBatch.slots = &slotsByRow[i]
			return pages[i].paint(context.WithValue(ctx, hubTitlePageKey{}, rowBatch))
		})
		if row != nil && late[i+1] != row {
			painted[row] = row.done()
		}
		if ctx.Err() != nil {
			break
		}
	}
	for i, row := range late {
		if !painted[row] {
			rows[i] = model.Hub{}
		}
	}
	for i, row := range rows {
		if row.HubIdentifier != "" {
			refs = append(refs, slotsByRow[i].refs...)
		}
	}
	if len(refs) > 0 {
		// One read supplies the IDs for every painted card.
		ids, err := s.variantIDsFor(ctx, refs)
		failures := 0 // in a row: a database that is gone is not asked for every row
		for i := range rows {
			slots := &slotsByRow[i]
			if rows[i].HubIdentifier == "" || len(slots.refs) == 0 {
				continue
			}
			ids := ids
			if err != nil {
				// What broke the read for all rows may concern only one.
				rowErr := err
				if failures < 2 {
					ids, rowErr = s.variantIDsFor(ctx, slots.refs)
				}
				if rowErr != nil {
					failures++
					s.log.Warn("Plex Home row left out", "row", rows[i].HubIdentifier, "err", rowErr)
					homeRowLeftOut(ctx, 0)
					rows[i] = model.Hub{}
					continue
				}
				failures = 0
			}
			for _, finish := range slots.finish {
				finish(ctx, ids)
			}
		}
	}

	return rows
}

// homeRowUnread reports an error that only says a row could not be read. Any
// other is about what the viewer may see, or a library that is gone, and stops
// the page.
func homeRowUnread(err error) bool {
	return pluginShelfErrorStatus(err) == http.StatusServiceUnavailable && !errors.Is(err, frontend.ErrPolicyUnconfirmed)
}

// pluginPageError is what a failed read of a plugin library's rows means for a
// page of this library that has rows of its own.
func pluginPageError(ctx context.Context, err error, rows int) error {
	if err == nil || ctx.Err() != nil || rows == 0 || !homeRowUnread(err) {
		return err
	}
	homeRowLeftOut(ctx, 0)
	return nil
}

// homeRowLeftOut marks a screen that lacks a row. Nobody keeps it, or only the
// server and for so long. A refresh behind a stored screen never takes its place.
func homeRowLeftOut(ctx context.Context, keep time.Duration) {
	responseexpiry.From(ctx).MarkUnread()
	homeLacksRow(ctx, keep, frontend.ReportHomeWorkPending)
}

// homeRowFailed is homeRowLeftOut for a row whose source has failed. Asking it again and
// again would only keep the rows that are there from the person: the screen goes out
// without it, and the next one asks once more.
func homeRowFailed(ctx context.Context, keep time.Duration) {
	homeLacksRow(ctx, keep, frontend.ReportHomeWorkLater)
}

// homeSourceFailed marks a screen that lacks the rows of a source for this error.
func homeSourceFailed(ctx context.Context, err error) {
	if frontend.SourceLate(err) {
		homeRowLeftOut(ctx, homeFailedRowRetry)
	} else {
		homeRowFailed(ctx, homeFailedRowRetry)
	}
}

func homeLacksRow(ctx context.Context, keep time.Duration, report func(context.Context)) {
	report(ctx)
	until := responseexpiry.Never
	if keep > 0 && ctx.Value(homeRefreshKey{}) == nil {
		until = time.Now().Add(keep)
	}
	responseexpiry.Note(ctx, until)
}

const (
	// homePagesAtOnce is how many rows are prepared and painted together. They
	// share their reads.
	homePagesAtOnce = 24
	// homeRowsAlways is how many rows even the slowest screen shows.
	homeRowsAlways = 6
)

// paintHomeRows prepares and paints the rows of a screen in the given order. The
// pages of one group are the pieces of one row. When the time is up, the rows
// that are not done stay empty. above is how many rows were painted before these:
// with one of them there is something to show, so all of these may be left out.
func (s *Server) paintHomeRows(ctx context.Context, pr *Request, above int, pages []hubRender, groups [][]int, prepare func(context.Context, int) hubRender) []model.Hub {
	rows := s.paintHomeRowsOnce(ctx, pr, above, pages, groups, prepare)
	s.widenHomeRows(ctx, pr, rows, pages)
	return rows
}

func (s *Server) paintHomeRowsOnce(ctx context.Context, pr *Request, above int, pages []hubRender, groups [][]int, prepare func(context.Context, int) hubRender) []model.Hub {
	rows := make([]model.Hub, len(pages))
	apart := homePaintsApart(ctx) // the first rows by themselves
	front, shown := homeFrontOf(ctx)
	for next := 0; next < len(groups); {
		first := next
		upTo := len(groups)
		if shown > 0 {
			// The page would leave the others out, but for as many as had nothing to show.
			if upTo = max(shown, first+shown-paintedGroups(rows, groups[:first])); upTo <= first {
				return rows
			}
		}
		part, done := ctx, func() bool { return true }
		something := front && paintedGroups(rows, groups[:first]) > 0
		if above > 0 || first >= homeRowsAlways || something {
			var ok bool
			if part, done, ok = homePart(ctx); !ok {
				return rows
			}
		}
		var chunk []hubRender
		var at []int
		var late map[int]*homeLateRow // the pages that may be left out, of those that share their reads with the first rows
		for ; next < len(groups) && len(at) < homePagesAtOnce; next++ {
			if above+next >= homeRowsAlways && !homeStep(ctx) {
				groups = groups[:next]
				break
			}
			if next-first >= homeRowsAlways && (homeIsSlow(ctx) || above+first == 0 && apart) || front && (!something && next > first || next-first >= homeFrontAtOnce) || next >= upTo {
				break // paint what there is before the time is up
			}
			var row *homeLateRow
			if above+first == 0 && next >= homeRowsAlways {
				row = newHomeLateRow(ctx)
			}
			inTime := row.context(part)
			for _, i := range groups[next] {
				if pages[i].paint == nil {
					pages[i] = prepare(inTime, i)
				}
			}
			if !row.prepared() {
				row.done()
				continue // it is not on this screen
			}
			for _, i := range groups[next] {
				if row != nil {
					if late == nil {
						late = map[int]*homeLateRow{}
					}
					late[len(chunk)] = row
				}
				chunk, at = append(chunk, pages[i]), append(at, i)
			}
		}
		painted := s.paintHomePages(part, pr, chunk, late)
		if !done() {
			return rows
		}
		for n, row := range painted {
			rows[at[n]], pages[at[n]] = row, chunk[n]
		}
		if !front || paintedGroups(rows, groups[:next]) > 0 {
			homeRowsPainted(ctx)
		}
	}
	return rows
}

// homeFrontAtOnce is how many rows of homeFront are made ready together once there is one,
// which is Continue Watching if that has anything. That one is made ready alone and may take
// as long as it needs. Of the others is lost what is not done when the time is up.
const homeFrontAtOnce = 3

// homeFrontOf reports whether this is a screen of homeFront, and how many rows the page
// takes, 0 when that isn't known.
func homeFrontOf(ctx context.Context) (front bool, shown int) {
	if steps, _ := ctx.Value(homeStepsKey{}).(*homeSteps); steps != nil && steps.front.Load() {
		return true, steps.shown
	}
	return false, 0
}

// homeFront decides whether a screen gets only the rows that the page will show, in their
// order, and of each only the cards that are shown. That is so when somebody waits with
// nothing to look at meanwhile and the disk is slow. The whole screen, which chooses among
// all rows and up to fifty cards of each, is made behind it. specs are the rows of places.
func (s *Server) homeFront(ctx context.Context, pr *Request, count int, places []homePagePlace, specs []frontend.Hub) ([]homePagePlace, bool) {
	steps, _ := ctx.Value(homeStepsKey{}).(*homeSteps)
	if steps == nil || !steps.work.first || steps.end.IsZero() {
		return places, false
	}
	ordered, shown := s.homeFrontOrder(ctx, pr, count, places, specs)
	if !homePaintsApart(ctx) && !s.homeReadsSlowly(ctx, count, ordered, specs) {
		return places, false
	}
	steps.shown = shown
	steps.front.Store(true)
	return ordered, true
}

// homeFrontSpare is how many more cards of a row are asked whether they may be shown, for
// those that may not. Each costs a viewer with limits several reads.
const homeFrontSpare = 4

// homeFrontHub is a row of homeFront with only its first n cards. Where it has more, the
// app gets the whole row when it is opened.
func homeFrontHub(h frontend.Hub, n int) frontend.Hub {
	if h.Key == 0 && len(hubCandidates(h)) > n {
		h.Items, h.PublishedItems, h.More = slices.Clip(hubCandidates(h)[:n]), nil, true
	}
	return h
}

// homeFrontPage makes a row of homeFront ready with its first n cards. If a viewer with
// limits may see less than half of what is shown, the next ones are asked for (wider).
func homeFrontPage(ctx context.Context, h frontend.Hub, count, n int, prepare func(ctx context.Context, h frontend.Hub, spare int) hubRender) hubRender {
	page := prepare(ctx, homeFrontHub(h, n), n-count)
	if h.Key == 0 && len(hubCandidates(h)) > n {
		page.least = (count + 1) / 2
		page.wider = func(ctx context.Context) hubRender {
			return homeFrontPage(ctx, h, count, n+count+homeFrontSpare, prepare)
		}
	}
	return page
}

// widenHomeRows fills the rows of homeFront that have few cards left, all at once, while
// there is time. rows and pages belong together.
func (s *Server) widenHomeRows(ctx context.Context, pr *Request, rows []model.Hub, pages []hubRender) {
	for {
		var at []int
		for i, page := range pages {
			if page.wider != nil && len(rows[i].Metadata) < page.least {
				at = append(at, i)
			}
		}
		if len(at) == 0 {
			return
		}
		part, done, ok := homePart(ctx)
		if !ok {
			return
		}
		chunk := make([]hubRender, len(at))
		for n, i := range at {
			chunk[n] = pages[i].wider(part)
		}
		painted := s.paintHomePages(part, pr, chunk, nil)
		if !done() {
			return
		}
		for n, i := range at {
			if pages[i].wider = chunk[n].wider; len(painted[n].Metadata) > len(rows[i].Metadata) {
				rows[i], pages[i] = painted[n], chunk[n]
			}
		}
	}
}

// homeFrontCandidates are the cards that homeFront needs of the rows the page will show.
func homeFrontCandidates(ctx context.Context, count int, places []homePagePlace, specs []frontend.Hub) (candidates []frontend.Title) {
	_, shown := homeFrontOf(ctx)
	for i, place := range places {
		if shown == 0 || place.rank < shown {
			candidates = append(candidates, hubCandidates(homeFrontHub(specs[i], count+homeFrontSpare))...)
		}
	}
	return candidates
}

// homeSlowRead is how long reading some of the cards of the first rows takes on a slow disk
// at least. From memory it is a millisecond or two, and a quick disk needs some twenty.
const homeSlowRead = 100 * time.Millisecond

// homeReadsSlowly reads what is dearest of the cards of the first rows. How long the
// candidates took says nothing of it: they can be in memory from a search just before.
func (s *Server) homeReadsSlowly(ctx context.Context, count int, places []homePagePlace, specs []frontend.Hub) bool {
	var keys []frontend.RatingKey
	for i, place := range places {
		if place.rank >= homeRowsAlways {
			continue
		}
		for _, title := range specs[i].Items[:min(len(specs[i].Items), count)] {
			keys = append(keys, title.Key)
		}
	}
	source, begun := s.libraryGUIDs(), time.Now()
	if source == nil {
		return false
	}
	if guids := source.CachedMany(ctx, keys); s.plexMetaOn() {
		s.libraryMetadata().CachedMany(ctx, provenKeys(keys, guids))
	}
	return time.Since(begun) > homeSlowRead
}

// homeFrontOrder ranks the rows as the page will show them, and those last that it leaves
// out. Only the page knows, and it is asked with the candidates, before any card is
// painted. shown is how many rows it takes, 0 when it can't tell.
func (s *Server) homeFrontOrder(ctx context.Context, pr *Request, count int, places []homePagePlace, specs []frontend.Hub) (ordered []homePagePlace, shown int) {
	source, ok := s.recommender().(frontend.NeutralHomeLayoutSource)
	if !ok || !s.designerPageActive() {
		return places, 0
	}
	hc := s.hubContext(pr, 0)
	var rows []frontend.NeutralHomeRow
	seen := map[string]bool{}
	for i, place := range places {
		if hub := specs[i]; place.rank >= 0 && place.id != "" && !seen[place.id] {
			seen[place.id] = true
			rows = append(rows, frontend.NeutralHomeRow{ID: place.id, Title: hub.Title, Type: hub.Type, Purpose: frontend.HomePurpose(hub),
				Items: slices.Clone(hub.Items[:min(len(hub.Items), count)]), ItemCount: len(hub.Items), PreviewOnFocus: hub.PreviewOnFocus, RankedTop10: hub.RankedTop10})
		}
	}
	arranged, err := source.FinalizeNeutralHome(ctx, pr.User, homeSituation(hc), "home", rows)
	if err != nil {
		return places, 0
	}
	rank := make(map[string]int, len(arranged))
	for i, row := range arranged {
		rank[row.ID] = i
	}
	taken := map[string]bool{}
	ordered = slices.Clone(places)
	for i, place := range ordered {
		if place.rank >= 0 {
			at, there := rank[place.id]
			if !there {
				at = len(arranged) + place.rank
			}
			ordered[i].rank = at
		}
		if ordered[i].rank < len(arranged) && (place.rank >= 0 || len(specs[i].Items) > 0) {
			taken[place.row] = true
		}
	}
	return ordered, len(taken)
}

// paintedGroups counts the rows that have something on them.
func paintedGroups(rows []model.Hub, groups [][]int) (n int) {
	for _, group := range groups {
		if slices.ContainsFunc(group, func(i int) bool { return rows[i].HubIdentifier != "" }) {
			n++
		}
	}
	return n
}

// liveHomePart is liveHomeRows, or nothing when the time is up.
func (s *Server) liveHomePart(ctx context.Context, r *http.Request, count int) ([]model.Hub, error) {
	part, done, ok := homePart(ctx)
	if !ok {
		return nil, nil
	}
	rows, err := s.liveHomeRows(r.WithContext(part), count)
	if !done() {
		return nil, ctx.Err()
	}
	return rows, err
}

// liveHomeFirst reads the Live now rows before the titles are painted: a few short
// reads, which a slow screen would otherwise come to when its time is up. They have a
// quarter of the time. read is false when that was not enough, and liveHomePart tries
// again behind the titles.
func (s *Server) liveHomeFirst(ctx context.Context, r *http.Request, count int) (rows []model.Hub, read bool, err error) {
	part, cancel, keep := ctx, context.CancelFunc(func() {}), func() {}
	if steps, _ := ctx.Value(homeStepsKey{}).(*homeSteps); steps != nil && !steps.end.IsZero() {
		all := steps.end.Sub(steps.started)
		until := steps.end.Add(min(homeCutBefore, all/3) / 2) // as for the last part
		if quarter := time.Now().Add(all / 4); quarter.Before(until) {
			until = quarter
		}
		part, cancel = context.WithDeadline(ctx, until)
		part, _, keep = responseexpiry.Fork(part)
	}
	defer cancel()
	rows, err = s.liveHomeRows(r.WithContext(part), count)
	if part.Err() != nil {
		return nil, false, ctx.Err()
	}
	keep()
	return rows, true, err
}

// playlistsHomePart is the same for the row of playlists.
func (s *Server) playlistsHomePart(ctx context.Context, pr *Request, count int) (model.Hub, bool) {
	part, done, ok := homePart(ctx)
	if !ok {
		return model.Hub{}, false
	}
	row, _, ok := s.playlistsHubProjection(part, pr, count)
	return row, done() && ok
}

// homePagePlace says where on the screen a page belongs: its row, and the place
// of that row in its library's list. Each library brings a piece of the same row.
type homePagePlace struct {
	row  string
	rank int
	id   string // the producer's name for it
}

// homeRowGroups orders the pages of all libraries row by row, the first rows
// first, with the pieces of a row together.
func homeRowGroups(ctx context.Context, places []homePagePlace) [][]int {
	rank := map[string]int{}
	pieces := map[string][]int{}
	var order []string
	for i, place := range places {
		if !homeWants(ctx, place.id) {
			continue
		}
		if old, ok := rank[place.row]; !ok {
			order = append(order, place.row)
			rank[place.row] = place.rank
		} else {
			rank[place.row] = min(old, place.rank)
		}
		pieces[place.row] = append(pieces[place.row], i)
	}
	slices.SortStableFunc(order, func(a, b string) int { return rank[a] - rank[b] })
	groups := make([][]int, len(order))
	for i, row := range order {
		groups[i] = pieces[row]
	}
	return groups
}
