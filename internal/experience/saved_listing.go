package experience

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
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

const (
	savedListingStore   = "vela-rows"
	savedListingVersion = 1
	// savedListingFresh is how long saved rows are shown without new ones being made. A
	// visit in memory is as old at most.
	savedListingFresh = 15 * time.Minute
	savedListingAge   = 8 * 24 * time.Hour
	savedListingBytes = 4 << 20
	// savedListingWait is how long new rows wait for the answer that shows the saved ones.
	savedListingWait = 15 * time.Second
	// savedListingBuilds is how many are made at the same time.
	savedListingBuilds = 2
)

// SavedListings is what RuntimeRowViews needs to save the rows of Home. Rights names the
// settings, the libraries and the viewer's limits by what they are.
type SavedListings struct {
	Store      frontend.PersonalHomeStore
	Rights     func(context.Context, *core.User) (string, error)
	Background func(func(context.Context)) bool
	// Read is ctx of the server as an app's request has it.
	Read func(context.Context) context.Context
}

type savedListing struct {
	Version  int               `json:"version"`
	BuiltAt  time.Time         `json:"builtAt"`
	Revision string            `json:"revision"`
	Rights   string            `json:"rights"`
	Rows     []RowViewSnapshot `json:"rows"`
}

type listingBuild func(context.Context, frontend.RowViewRequest) (rows []RowViewSnapshot, viewerRevision string, err error)

type savedListingRuntime struct {
	d       RuntimeRowViews
	options *RowViewOptions
	build   listingBuild
	places  chan struct{}
	mu      sync.Mutex
	renewed map[string]bool // those being made
	direct  map[string]bool // those that lacked rows: the next opening makes its own
}

func savedListingKey(req frontend.RowViewRequest) string {
	doc, _ := json.Marshal([]any{savedListingVersion, req.Device.Language, req.Device.Platform, req.Device.Product})
	sum := sha256.Sum256(doc)
	return hex.EncodeToString(sum[:]) + "\n"
}

func (l *savedListingRuntime) rows(ctx context.Context, req frontend.RowViewRequest) ([]RowViewSnapshot, error) {
	key := savedListingKey(req)
	id := strconv.FormatInt(req.Viewer.ID, 10) + "\n" + key
	if !req.Refresh && !l.asksDirect(id) {
		if rows, current, ok := l.load(ctx, req, key); ok {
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

func (l *savedListingRuntime) asksDirect(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	direct := l.direct[id]
	delete(l.direct, id)
	return direct
}

// make puts the rows together and saves them if none is missing.
func (l *savedListingRuntime) make(ctx context.Context, req frontend.RowViewRequest, key string) (rows []RowViewSnapshot, whole bool, err error) {
	rights, rightsErr := l.d.Saved.Rights(ctx, req.Viewer)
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
	saved := savedListing{Version: savedListingVersion, BuiltAt: at, Revision: revision, Rights: rights, Rows: make([]RowViewSnapshot, len(rows))}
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
// are due.
func (l *savedListingRuntime) load(ctx context.Context, req frontend.RowViewRequest, key string) (rows []RowViewSnapshot, current, ok bool) {
	text, err := l.d.Saved.Store.LoadPersonalHome(ctx, savedListingStore, req.Viewer.ID, key)
	if err != nil || len(text) == 0 {
		return nil, false, false
	}
	doc, err := store.UnpackJSONText(string(text), 4*savedListingBytes)
	if err != nil {
		return nil, false, false
	}
	var saved savedListing
	if json.Unmarshal(doc, &saved) != nil || saved.Version != savedListingVersion || time.Since(saved.BuiltAt) > savedListingAge {
		return nil, false, false
	}
	viewer, err := bootstrapActive(ctx, l.d.Active, req.Viewer.ID)
	if err != nil || viewer == nil {
		return nil, false, false
	}
	revision, err := l.d.rowViewRevision(ctx, viewer)
	if err != nil || revision != saved.Revision {
		return nil, false, false
	}
	if rights, err := l.d.Saved.Rights(ctx, viewer); err != nil || rights == "" || rights != saved.Rights {
		return nil, false, false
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
		return nil, false, false
	}
	return rows, time.Since(saved.BuiltAt) < savedListingFresh, true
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
					holds = visibility.RowTitle(ctx, viewer, &title, listed) && (listed || available[key])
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
			if !whole {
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
