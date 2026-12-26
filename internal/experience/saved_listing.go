package experience

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

// The rows of a viewer's Home, with the names of what is in them, are saved each time they
// are put together: that takes most of the time that Home takes. The next one shows them
// again, after a start as well as a quarter of an hour later, and new ones are put together
// behind it, for the opening after that. Nothing on them is believed. Each title, each
// collection and each channel is asked for as in new rows, and what the viewer may not see
// now, or what isn't in a collection any more, is left out. When the viewer or the owner has
// changed anything that says what the rows are, they are put together at once.
//
// A setting, a library or another account that was changed throws none away either: the
// titles are held against what the viewer may see now, and a row that is named after one
// of them is left out until there are new ones.
//
// What the rows are made from is another matter: a film that can be played now belongs on
// them, but nobody has to wait for it. The saved rows are shown, and new ones are made as
// soon as that answer is gone, so that the next opening has the film.

const (
	savedListingStore   = "vela-rows"
	savedListingVersion = 1
	// savedListingFresh is how long saved rows are shown without new ones being made while
	// nothing that they are made from has changed. A visit in memory is as old at most.
	savedListingFresh = 15 * time.Minute
	savedListingAge   = 8 * 24 * time.Hour
	savedListingBytes = 4 << 20
	// savedListingWait is how long new rows wait for the answer that shows the saved ones.
	savedListingWait = 15 * time.Second
	// savedListingEvery is the time between two rounds of new rows for one viewer, whose
	// devices share it. During a scan there is something new all the time.
	savedListingEvery = time.Minute
	// savedListingYield is how long new rows let those go first who wait for a page.
	savedListingYield = time.Minute
	// savedListingBuilds is how many are made at the same time.
	savedListingBuilds = 2
)

// SavedListings is what RuntimeRowViews needs to save the rows of Home. Rights names the
// settings, the libraries and the viewer's limits by what they are.
type SavedListings struct {
	Store      frontend.PersonalHomeStore
	Rights     func(context.Context, *core.User) (string, error)
	Background func(func(context.Context)) bool
	// Counts names what rows are made from by how often it has changed since the start: titles
	// that can be played, the titles of libraries, the items of plugins. Nil counts nothing.
	Counts func() string
	// Busy reports that somebody waits for a page. Nil is nobody.
	Busy func() bool
	// Read is ctx of the server as an app's request has it.
	Read func(context.Context) context.Context
}

type savedListing struct {
	Version  int               `json:"version"`
	BuiltAt  time.Time         `json:"builtAt"`
	Revision string            `json:"revision"`
	Rights   string            `json:"rights"`
	Made     string            `json:"made"` // from what, by its content
	Run      string            `json:"run"`
	Counts   string            `json:"counts"` // from what, as counted in that run
	Rows     []RowViewSnapshot `json:"rows"`
}

type listingBuild func(context.Context, frontend.RowViewRequest) (rows []RowViewSnapshot, viewerRevision string, err error)

type savedListingRuntime struct {
	d       RuntimeRowViews
	options *RowViewOptions
	build   listingBuild
	places  chan struct{}
	run     string
	every   time.Duration
	yield   time.Duration
	mu      sync.Mutex
	renewed map[string]bool // those being made
	direct  map[string]bool // those whose last round came to nothing (asksDirect)
	asked   map[string]time.Time
	rounds  map[int64]time.Time
}

type rowListingRevisionKey struct{}

// counts names what the rows are made from in this run.
func (l *savedListingRuntime) counts(ctx context.Context) string {
	listing, _ := ctx.Value(rowListingRevisionKey{}).(string)
	if l.d.Saved.Counts == nil {
		return listing
	}
	return listing + "\n" + l.d.Saved.Counts()
}

// sameCounts compares them. The counts of another run say nothing.
func (l *savedListingRuntime) sameCounts(ctx context.Context, saved savedListing) bool {
	return saved.Run != l.run || saved.Counts == l.counts(ctx)
}

// titles moves with each title that is new, gone, or allowed to others than before.
func (l *savedListingRuntime) titles(ctx context.Context, viewer *core.User) (string, error) {
	var pending uint64
	if l.d.PendingWatch != nil {
		pending = l.d.PendingWatch(viewer.ID)
	}
	revision, err := ReadVelaHomeRevision(ctx, l.d.DB, viewer.ID, pending)
	return fmt.Sprint(revision.Policy, revision.MovieHubs.Generation, revision.ShowHubs.Generation), err
}

// inputs names both, for a visit in memory.
func (l *savedListingRuntime) inputs(ctx context.Context, req frontend.RowViewRequest) (string, error) {
	titles, err := l.titles(ctx, req.Viewer)
	return titles + "\n" + l.counts(ctx), err
}

func savedListingKey(req frontend.RowViewRequest) string {
	doc, _ := json.Marshal([]any{savedListingVersion, req.Device.Language, req.Device.Platform, req.Device.Product})
	sum := sha256.Sum256(doc)
	return hex.EncodeToString(sum[:]) + "\n"
}

func (l *savedListingRuntime) rows(ctx context.Context, req frontend.RowViewRequest) ([]RowViewSnapshot, error) {
	key := savedListingKey(req)
	id := strconv.FormatInt(req.Viewer.ID, 10) + "\n" + key
	if !req.Refresh {
		if rows, current, old, ok := l.load(ctx, req, key); ok && !(old && l.asksDirect(id)) {
			if !current {
				frontend.ReportHomeWorkPending(ctx)
				l.renewBehind(ctx, req, key, id)
			}
			return rows, nil
		}
	}
	rows, _, err := l.make(ctx, req, key)
	return rows, err
}

// asksDirect reports that an opening makes its own rows although there are saved ones: those are
// old, and the round behind them came to nothing. What is never whole costs that once in
// savedListingFresh, not at every opening.
func (l *savedListingRuntime) asksDirect(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.direct[id] || time.Since(l.asked[id]) < savedListingFresh {
		return false
	}
	delete(l.direct, id)
	for other, at := range l.asked {
		if time.Since(at) >= savedListingFresh {
			delete(l.asked, other)
		}
	}
	l.asked[id] = time.Now()
	return true
}

// make puts the rows together and saves them if none is missing.
func (l *savedListingRuntime) make(ctx context.Context, req frontend.RowViewRequest, key string) (rows []RowViewSnapshot, whole bool, err error) {
	rights, rightsErr := l.d.Saved.Rights(ctx, req.Viewer)
	titles, err := l.titles(ctx, req.Viewer)
	if err != nil {
		return nil, false, err
	}
	counts := l.counts(ctx)
	var pending atomic.Bool
	observed := frontend.WithHomeWorkPending(ctx, func() {
		pending.Store(true)
		frontend.ReportHomeWorkPending(ctx)
	})
	at := time.Now()
	rows, revision, err := l.build(observed, req)
	if err != nil {
		return nil, false, err
	}
	if pending.Load() || len(rows) == 0 || rightsErr != nil || rights == "" {
		return rows, false, nil
	}
	saved := savedListing{Version: savedListingVersion, BuiltAt: at, Revision: revision, Rights: rights,
		Made: titles + "\n" + rows[0].Revision, Run: l.run, Counts: counts, Rows: make([]RowViewSnapshot, len(rows))}
	for i, row := range rows {
		row.Row.Entries, row.Row.Items = nil, nil
		row.Row.Handle, row.Row.ImpressionID = "", ""
		saved.Rows[i] = row
	}
	doc, err := json.Marshal(saved)
	if err != nil {
		return rows, false, nil
	}
	if text := store.PackJSONText(doc, savedListingBytes, 4*savedListingBytes); text != "" {
		err = l.d.Saved.Store.SavePersonalHome(context.WithoutCancel(ctx), savedListingStore, req.Viewer.ID, key, []byte(text))
	}
	if err != nil {
		slog.DebugContext(ctx, "the rows of a Vela Home were not saved", "err", err)
	}
	return rows, err == nil, nil
}

// load returns the saved rows with what holds of them now. current is false when new ones
// are due, and old is true when that is for their age.
func (l *savedListingRuntime) load(ctx context.Context, req frontend.RowViewRequest, key string) (rows []RowViewSnapshot, current, old, ok bool) {
	text, err := l.d.Saved.Store.LoadPersonalHome(ctx, savedListingStore, req.Viewer.ID, key)
	if err != nil || len(text) == 0 {
		return nil, false, false, false
	}
	doc, err := store.UnpackJSONText(string(text), 4*savedListingBytes)
	if err != nil {
		return nil, false, false, false
	}
	var saved savedListing
	if json.Unmarshal(doc, &saved) != nil || saved.Version != savedListingVersion || time.Since(saved.BuiltAt) > savedListingAge {
		return nil, false, false, false
	}
	viewer, err := bootstrapActive(ctx, l.d.Active, req.Viewer.ID)
	if err != nil || viewer == nil {
		return nil, false, false, false
	}
	revision, err := l.d.rowViewRevision(ctx, viewer)
	if err != nil || revision != saved.Revision {
		return nil, false, false, false
	}
	rights, err := l.d.Saved.Rights(ctx, viewer)
	if err != nil || rights == "" {
		return nil, false, false, false
	}
	if rights != saved.Rights {
		saved.Rows = slices.DeleteFunc(saved.Rows, func(row RowViewSnapshot) bool {
			return frontend.RowView{Key: row.Row.ID, Kind: row.Row.Kind}.TellsTitle()
		})
		if len(saved.Rows) == 0 {
			return nil, false, false, false
		}
	}
	situation, there := ctx.Value(rowListingSituationKey{}).(core.HomeSituation)
	if !there {
		situation = l.d.Situation(snapshotRequest(req))
	}
	revision = l.d.placementRevision(ctx, req.Placement, viewer, revision)
	rows = saved.Rows
	for i := range rows {
		row := &rows[i]
		row.Situation, row.Revision, row.Placement, row.ViewID, row.Tab, row.Item, row.saved = situation, revision, req.Placement, req.ViewID, req.Tab, req.Item, true
	}
	if !l.leaveOut(ctx, viewer, req, rows) {
		return nil, false, false, false
	}
	titles, err := l.titles(ctx, viewer)
	if err != nil {
		return nil, false, false, false
	}
	old = time.Since(saved.BuiltAt) >= savedListingFresh
	current = !old && rights == saved.Rights && saved.Made == titles+"\n"+revision && l.sameCounts(ctx, saved)
	return rows, current, old, true
}

// leaveOut takes out what the viewer may not see now, or what is gone. Rows are checked
// afterwards as new ones are; that fails a row for one such title.
func (l *savedListingRuntime) leaveOut(ctx context.Context, viewer *core.User, req frontend.RowViewRequest, rows []RowViewSnapshot) bool {
	ctx = core.WithPublishedAvailability(core.WithCatalogViewer(ctx, viewer))
	var keys []core.RatingKey
	seen := map[core.RatingKey]bool{}
	for _, row := range rows {
		for _, ref := range row.Entries {
			if ref.Kind != string(frontend.RowEntryTitle) {
				continue
			}
			key, err := core.ParseRatingKey(ref.ID)
			if err != nil {
				return false
			}
			if !seen[key] {
				seen[key] = true
				keys = append(keys, key)
			}
		}
	}
	titles, err := l.d.CachedGetMany(ctx, keys)
	if err != nil {
		return false
	}
	visibility := l.d.Visibility
	visibility.GetTitle = func(ctx context.Context, key core.RatingKey) (*core.Title, error) {
		if title, ok := titles[key]; ok {
			return &title, nil
		}
		return l.d.CachedGet(ctx, key)
	}
	if l.d.CurrentAvailable != nil {
		visibility.FilterAvailable = l.d.CurrentAvailable
	}
	all := make([]core.Title, 0, len(titles))
	for _, key := range keys {
		if title, ok := titles[key]; ok {
			all = append(all, title)
		}
	}
	available := map[core.RatingKey]bool{}
	for _, title := range visibility.Available(ctx, viewer, all) {
		available[title.Key] = true
	}
	// With a share of the libraries, the rules of the one that holds a title count as well, and
	// only the question about that title asks for them.
	titleCtx, shared := ctx, visibility.TitleScope != nil && frontend.LibraryRestricted(viewer)
	if shared && visibility.PrepareTitleScope != nil {
		titleCtx = visibility.PrepareTitleScope(ctx, viewer, all)
	}
	type judged struct {
		kind, id string
		listed   bool
	}
	verdicts := map[judged]bool{}
	// Channels and collections are asked for together, as in a row of them.
	var channels []core.NeutralEntryRef
	var cards []core.RatingKey
	for _, row := range rows {
		for _, ref := range row.Entries {
			question := judged{ref.Kind, ref.ID, ref.Watchlist || ref.DetailCollectionMember}
			if _, known := verdicts[question]; known {
				continue
			}
			switch frontend.RowEntryKind(ref.Kind) {
			case frontend.RowEntryLiveChannel:
				verdicts[question] = false
				channels = append(channels, ref)
			case frontend.RowEntryCollection:
				if key, err := core.ParseRatingKey(ref.ID); err == nil {
					cards = append(cards, key)
				}
			}
		}
	}
	if len(channels) > 0 && l.d.Live != nil {
		entries, err := snapshotLiveEntries(ctx, viewer, l.d.Live, channels)
		if err != nil {
			return false
		}
		for _, entry := range entries {
			if entry.LiveChannel != nil {
				verdicts[judged{string(frontend.RowEntryLiveChannel), entry.LiveChannel.ID, false}] = true
			}
		}
	}
	if checker, ok := l.d.Collections.(collectionCardHeaders); ok && len(cards) > 0 {
		headers, err := checker.CollectionCardHeaders(ctx, viewer, cards)
		if err != nil {
			return false
		}
		ctx = context.WithValue(ctx, rowCardHeadersKey{}, headers)
	}
	for i := range rows {
		kept := rows[i].Entries[:0]
		for _, ref := range rows[i].Entries {
			listed := ref.Watchlist || ref.DetailCollectionMember
			question := judged{ref.Kind, ref.ID, listed}
			holds, known := verdicts[question]
			if !known {
				key, _ := core.ParseRatingKey(ref.ID)
				title, there := titles[key]
				if ref.Kind == string(frontend.RowEntryTitle) && there {
					// Whether it is available was asked above for all of them at once.
					holds = listed || available[key]
					if holds && shared {
						holds = visibility.RowTitle(titleCtx, viewer, &title, listed)
					} else if holds {
						holds = visibility.Playable(ctx, viewer, &title)
					}
				} else {
					_, err := l.options.ResolveEntry(ctx, viewer, req.Device, req.Protocol, ref)
					holds = err == nil
				}
				verdicts[question] = holds
			}
			if holds {
				kept = append(kept, ref)
			}
		}
		rows[i].Entries = kept
	}
	return ctx.Err() == nil
}

// renewBehind makes new rows once the answer with the saved ones is gone.
func (l *savedListingRuntime) renewBehind(answer context.Context, req frontend.RowViewRequest, key, id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.renewed[id] {
		return
	}
	l.renewed[id] = l.d.Saved.Background(func(server context.Context) {
		whole := false
		defer func() {
			l.mu.Lock()
			delete(l.renewed, id)
			if whole {
				delete(l.direct, id)
			} else {
				l.direct[id] = true
			}
			l.mu.Unlock()
			core.HomeWorkSettled() // the pages with the saved rows can be made again
		}()
		waited := time.NewTimer(savedListingWait)
		defer waited.Stop()
		select {
		case <-answer.Done():
		case <-waited.C:
		case <-server.Done():
			return
		}
		if !l.waitForRound(server, req.Viewer.ID) {
			return
		}
		select {
		case l.places <- struct{}{}:
			defer func() { <-l.places }()
		case <-server.Done():
			return
		}
		ctx := reqmemo.With(l.d.Saved.Read(server))
		viewer, err := l.d.Active(ctx, req.Viewer.ID)
		if err != nil || viewer == nil {
			return
		}
		req.Viewer = viewer
		if l.options.PrepareListing != nil {
			if ctx, _, err = l.options.PrepareListing(ctx, req); err != nil {
				return
			}
		}
		if _, whole, err = l.make(ctx, req, key); err != nil && ctx.Err() == nil {
			slog.DebugContext(ctx, "new rows of a Vela Home were not made", "viewer", viewer.ID, "err", err)
		}
	})
}

// waitForRound waits until new rows are due for a viewer again and nobody waits for a page,
// but no longer than savedListingYield for the latter.
func (l *savedListingRuntime) waitForRound(ctx context.Context, viewer int64) bool {
	wait := func(d time.Duration) bool {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-timer.C:
			return true
		case <-ctx.Done():
			return false
		}
	}
	for {
		l.mu.Lock()
		now := time.Now()
		due := l.rounds[viewer].Add(l.every).Sub(now)
		if due <= 0 {
			for id, at := range l.rounds {
				if now.Sub(at) >= l.every {
					delete(l.rounds, id)
				}
			}
			l.rounds[viewer] = now
		}
		l.mu.Unlock()
		if due <= 0 {
			break
		}
		if !wait(due) {
			return false
		}
	}
	for until := time.Now().Add(l.yield); l.d.Saved.Busy != nil && l.d.Saved.Busy() && time.Now().Before(until); {
		if !wait(100 * time.Millisecond) {
			return false
		}
	}
	return ctx.Err() == nil
}
