package personalize

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// holdGenerator makes a generator wait until release is closed.
func holdGenerator(t *testing.T, kind string) (release chan struct{}) {
	t.Helper()
	release = make(chan struct{})
	i := slices.IndexFunc(generators, func(g generator) bool { return g.kind == kind })
	run := generators[i].run
	generators[i].run = func(b *builder) []*candRow {
		<-release
		return run(b)
	}
	t.Cleanup(func() { generators[i].run = run })
	return release
}

// After an update from a release that stored no recommendations there is no
// model at all. The first Home waits for the quick rows and says that more
// come; once the model is whole, Home has all of them.
func TestFirstHomeWithoutAnyModel(t *testing.T) {
	release := holdGenerator(t, KindShowcase)
	h := newHarness(t, func(o *Options) { o.FirstModelWait = time.Minute })
	u := core.User{ID: 9, Username: "new"}
	home := func() (ids []string, pending bool) {
		ctx := core.WithHomeWorkPending(context.Background(), func() { pending = true })
		hubs, err := h.e.HomeHubsFor(ctx, &u, hubContext(testNow, core.DeviceTV), 12)
		if err != nil {
			t.Fatal(err)
		}
		for _, hub := range hubs {
			ids = append(ids, hub.ID)
		}
		return ids, pending
	}
	showcase := func(id string) bool { return strings.HasPrefix(id, "home.showcase.") }

	first, pending := home()
	if !slices.Contains(first, "home.top10.today") || slices.ContainsFunc(first, showcase) || !pending {
		t.Fatalf("first Home: %v, pending %v; want the quick rows, marked unfinished", first, pending)
	}
	shared := h.e.ensureModel(genericID)
	close(release)
	<-shared.done
	if shared.err != nil {
		t.Fatal(shared.err)
	}
	whole, pending := home()
	if !slices.ContainsFunc(whole, showcase) || pending {
		t.Fatalf("Home with the whole model: %v, pending %v", whole, pending)
	}
	var stored int
	if err := h.db.QueryRow(`SELECT COUNT(*) FROM home_published WHERE kind=? AND scope=?`, modelOutputKind, modelOutputScope(genericID)).Scan(&stored); err != nil || stored != 1 {
		t.Fatalf("%d shared models stored: %v", stored, err)
	}
}

// slowCharts is a catalogue whose provider does not answer. It reports every
// read of the first pass that could leave the stored titles.
type slowCharts struct {
	*fakeCatalog
	t       *testing.T
	release <-chan struct{}
	asked   chan struct{}
	once    sync.Once
}

func (c *slowCharts) outside(ctx context.Context, what string) {
	if core.LocalResponse(ctx) {
		c.t.Errorf("the first pass asked for %s", what)
	}
}

func (c *slowCharts) BuildList(ctx context.Context, list string, t core.MediaType, limit int) ([]core.Title, error) {
	c.outside(ctx, list)
	c.once.Do(func() { close(c.asked) })
	select {
	case <-c.release:
		return c.fakeCatalog.List(ctx, list, t, limit)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *slowCharts) List(ctx context.Context, list string, t core.MediaType, limit int) ([]core.Title, error) {
	c.outside(ctx, list)
	return c.fakeCatalog.List(ctx, list, t, limit)
}

func (c *slowCharts) Similar(ctx context.Context, key core.RatingKey, limit int) ([]core.Title, error) {
	c.outside(ctx, "similar titles")
	return c.fakeCatalog.Similar(ctx, key, limit)
}

func (c *slowCharts) Get(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	c.outside(ctx, "a title's details")
	return c.fakeCatalog.Get(ctx, key)
}

func (c *slowCharts) Children(ctx context.Context, key core.RatingKey) ([]core.Title, error) {
	c.outside(ctx, "seasons")
	return c.fakeCatalog.Children(ctx, key)
}

func (c *slowCharts) Collection(ctx context.Context, id int64) (string, []core.Title, error) {
	c.outside(ctx, "a collection")
	return c.fakeCatalog.Collection(ctx, id)
}

// The first Home does not wait for charts, whether they are slow or never come.
// An app that keeps its list is given the first rows as one; the others are told
// that more follows. The charts are in the model that follows.
func TestFirstHomeDoesNotWaitForCharts(t *testing.T) {
	for _, kept := range []bool{false, true} {
		release := make(chan struct{})
		charts := &slowCharts{t: t, release: release, asked: make(chan struct{})}
		h := newHarness(t, func(o *Options) {
			o.FirstModelWait, o.SourceTimeout = time.Minute, time.Hour
			charts.fakeCatalog = o.Catalog.(*fakeCatalog)
			o.Catalog = charts
		})
		u := core.User{ID: 9, Username: "new"}
		home := func() (ids []string, pending bool) {
			ctx := core.WithHomeWorkPending(context.Background(), func() { pending = true })
			if kept {
				ctx = core.WithKeptHome(ctx)
			}
			hubs, err := h.e.HomeHubsFor(ctx, &u, hubContext(testNow, core.DeviceTV), 12)
			if err != nil {
				t.Fatal(err)
			}
			for _, hub := range hubs {
				ids = append(ids, hub.ID)
			}
			return ids, pending
		}
		first, pending := home()
		if len(first) < 3 || !slices.Contains(first, "home.top10.today") || pending == kept {
			t.Fatalf("kept %t: first Home %v, pending %v", kept, first, pending)
		}
		<-charts.asked // the second pass waits for them now
		var stored int
		if err := h.db.QueryRow(`SELECT COUNT(*) FROM home_published WHERE kind=? AND scope=?`, modelOutputKind, modelOutputScope(genericID)).Scan(&stored); err != nil || stored != 0 {
			t.Fatalf("kept %t: %d first models stored: %v", kept, stored, err)
		}
		shared := h.e.ensureModel(genericID)
		close(release)
		<-shared.done
		if whole, pending := home(); len(whole) <= len(first) || pending || shared.err != nil {
			t.Fatalf("kept %t: Home with the charts %v, pending %v, %v", kept, whole, pending, shared.err)
		}
	}
}

// A build that takes longer than Home may wait does not hold Home up.
func TestFirstHomeGivesUpOnASlowModel(t *testing.T) {
	release := holdGenerator(t, KindTop10Today)
	h := newHarness(t, func(o *Options) { o.FirstModelWait = time.Millisecond })
	defer close(release)
	pending := false
	ctx := core.WithHomeWorkPending(context.Background(), func() { pending = true })
	if _, err := h.e.HomeHubsFor(ctx, &core.User{ID: 9}, hubContext(testNow, core.DeviceTV), 12); err != nil || !pending {
		t.Fatalf("Home without a model: pending %v, %v", pending, err)
	}
}

// A page whose wait ends before the first rows are all there gets those that
// are, and later pages get the rest.
func TestFirstHomeTakesTheRowsThatAreReady(t *testing.T) {
	release := holdGenerator(t, KindPopular)
	h := newHarness(t, func(o *Options) { o.FirstModelWait = time.Millisecond })
	u := core.User{ID: 9}
	home := func(kept bool) (rows int, pending bool) {
		ctx := core.WithHomeWorkPending(context.Background(), func() { pending = true })
		if kept {
			ctx = core.WithKeptHome(ctx)
		}
		hubs, err := h.e.HomeHubsFor(ctx, &u, hubContext(testNow, core.DeviceTV), 12)
		if err != nil {
			t.Fatal(err)
		}
		return len(hubs), pending
	}
	home(false)
	shared := h.e.ensureModel(genericID)
	for ready := false; !ready; { // the rows before the one that is held
		h.e.mu.Lock()
		ready = h.e.firstRows != nil && slices.ContainsFunc(h.e.firstRows.rows, func(row *candRow) bool { return row.kind == KindTopRated })
		h.e.mu.Unlock()
	}
	some, pending := home(false)
	if _, kept := home(true); some < 2 || !pending || !kept {
		t.Fatalf("%d rows while the others are built, pending %v, for an app that keeps its list %v", some, pending, kept)
	}
	close(release)
	<-shared.done
	if all, _ := home(false); all <= some || shared.err != nil {
		t.Fatalf("%d rows with the whole model, %d before, %v", all, some, shared.err)
	}
}

// The start builds the shared model when none was ever stored, and only then.
// Its first rows do not wait until Ether listens.
func TestStartBuildsAMissingSharedModel(t *testing.T) {
	ready := make(chan struct{})
	h := newHarness(t, func(o *Options) {
		o.Ready = ready
		o.SharedSectionGateRevisions = func(context.Context) ([2]string, error) {
			select {
			case <-ready:
				return [2]string{"movies", "shows"}, nil
			default:
				return [2]string{}, nil // as before the release check is built
			}
		}
	})
	asked := func(e *Engine) (*flight, bool) {
		e.ReadAhead(9)
		e.mu.Lock()
		ahead := e.ahead[genericID]
		e.mu.Unlock()
		<-ahead.done
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.flights[genericID], e.flights[genericID] != nil || e.models[genericID] != nil
	}
	building, ok := asked(h.e)
	if !ok {
		t.Fatal("nobody builds the first shared model")
	}
	<-h.e.firstModel
	close(ready)
	if building != nil {
		<-building.done
	}
	h.e.mu.Lock()
	gate := h.e.models[genericID].sharedGate
	h.e.mu.Unlock()
	if gate[0] != "movies" {
		t.Errorf("the whole model has the release check of the start: %q", gate)
	}
	opts := h.e.opts
	again, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if _, ok := asked(again); ok {
		t.Fatal("a stored shared model was built again at the start")
	}
}

// The whole model can come in the same clock minute as the first one. A viewer
// whose model was chosen for that minute sees it at once all the same.
func TestWholeModelInTheMinuteOfTheFirst(t *testing.T) {
	for _, correction := range []bool{false, true} {
		h := newHarness(t, func(o *Options) { o.FirstModelWait = time.Minute })
		u := core.User{ID: 9, Username: "new"}
		// The viewer's own build is not held, only the shared one.
		release := make(chan struct{})
		i := slices.IndexFunc(generators, func(g generator) bool { return g.kind == KindShowcase })
		run := generators[i].run
		generators[i].run = func(b *builder) []*candRow {
			if b.generic {
				<-release
			}
			return run(b)
		}
		home := func() (showcase, pending bool) {
			ctx := core.WithHomeWorkPending(context.Background(), func() { pending = true })
			hubs, err := h.e.HomeHubsFor(ctx, &u, hubContext(testNow, core.DeviceTV), 12)
			if err != nil {
				t.Fatal(err)
			}
			return slices.ContainsFunc(hubs, func(hub core.Hub) bool { return strings.HasPrefix(hub.ID, "home.showcase.") }), pending
		}
		home()
		<-h.e.ensureModel(u.ID).done
		if correction {
			// A correction is being built: the page uses the shared model.
			h.e.mu.Lock()
			h.e.flights[u.ID] = &flight{done: make(chan struct{}), fresh: true, started: true}
			h.e.mu.Unlock()
		}
		if _, pending := home(); !pending {
			t.Fatalf("correction %v: Home on a first model is not marked unfinished", correction)
		}
		shared := h.e.ensureModel(genericID)
		close(release)
		<-shared.done
		showcase, pending := home()
		if pending || correction && !showcase || strings.Contains(h.e.PageListingRevision(u.ID, testNow), ".first") {
			t.Errorf("correction %v, whole model in the same minute: showcase %v, pending %v, revision %s", correction, showcase, pending, h.e.PageListingRevision(u.ID, testNow))
		}
		h.e.mu.Lock()
		if correction {
			delete(h.e.flights, u.ID)
		}
		h.e.mu.Unlock()
		generators[i].run = run
	}
}
