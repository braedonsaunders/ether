package collections

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Tests read a list right after saving it, however busy the machine is.
func init() { SaveWait = 10 * time.Minute }

// heldCatalog brings a list only when the test lets it.
type heldCatalog struct {
	*catalog.Catalog
	mu    sync.Mutex
	asked []string
	asks  chan string
	give  chan struct{}
	ended chan error // why an ask was not answered
}

func (c *heldCatalog) List(ctx context.Context, list string, typ core.MediaType, limit int) ([]core.Title, error) {
	c.mu.Lock()
	c.asked = append(c.asked, list)
	c.mu.Unlock()
	c.asks <- list
	select {
	case <-c.give:
	case <-ctx.Done():
		c.ended <- context.Cause(ctx)
		return nil, ctx.Err()
	}
	id := int64(1)
	if list != "popular" {
		id = 2
	}
	return []core.Title{{Key: core.MovieKey(id), Type: core.TypeMovie}}, nil
}

func (c *heldCatalog) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.asked)
}

func newHeldService(t *testing.T) (*Service, *heldCatalog) {
	t.Helper()
	db, err := store.OpenPath(t.Context(), filepath.Join(t.TempDir(), "ether.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	c := &heldCatalog{asks: make(chan string, 16), give: make(chan struct{}), ended: make(chan error, 16)}
	if c.Catalog, err = catalog.New(db, nil, config.Catalog{Language: "en-US", Region: "US"}, slog.Default()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Catalog.Close)
	for id, name := range map[int64]string{1: "One", 2: "Two"} {
		if err := c.UpsertTitle(t.Context(), core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, IDs: core.IDs{TMDB: id}, Title: name,
			Popularity: float64(id), Released: time.Date(2001, 2, 3, 0, 0, 0, 0, time.UTC)}, true); err != nil {
			t.Fatal(err)
		}
	}
	s, err := New(db, c, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	return s, c
}

// answerSavesAtOnce leaves a save no time at all to wait for its list.
func answerSavesAtOnce(t *testing.T) {
	was := SaveWait
	SaveWait = 0
	t.Cleanup(func() { SaveWait = was })
}

func heldSpec(list, description string) core.CollectionSpec {
	return core.CollectionSpec{Name: "Held", Description: description, MediaType: MediaMovie, Match: MatchAll, Refresh: RefreshDaily, Sort: "source",
		Sources: []core.CollectionSource{{Kind: "tmdbList", List: list}}}
}

// waitBuilt waits until the collection's own list is stored.
func waitBuilt(t *testing.T, s *Service, id string) *specRow {
	t.Helper()
	for {
		row, err := s.rowByID(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if row.buildHash != "" && !row.lastBuilt.IsZero() {
			return row
		}
		time.Sleep(time.Millisecond)
	}
}

// Whoever saves a large collection and then writes its description has one list built, and
// gets it: the description starts no other and doesn't throw away the one being built.
func TestADescriptionLeavesTheListBeingBuiltAlone(t *testing.T) {
	s, c := newHeldService(t)
	answerSavesAtOnce(t)
	sp, err := s.CreateSpec(t.Context(), heldSpec("popular", ""))
	if err != nil {
		t.Fatal(err)
	}
	if sp.LastBuiltAt != nil || sp.Fill == nil || !sp.Fill.Running {
		t.Errorf("the save says %+v of a list that is being built", sp.Fill)
	}
	<-c.asks
	for _, text := range []string{"first", "second", "third"} {
		sp, err := s.UpdateSpec(t.Context(), sp.ID, heldSpec("popular", text))
		if err != nil {
			t.Fatal(err)
		}
		if sp.Description != text || sp.Fill == nil || !sp.Fill.Running {
			t.Errorf("saved as %q, fill %+v", sp.Description, sp.Fill)
		}
	}
	close(c.give)
	row := waitBuilt(t, s, sp.ID)
	if n := c.count(); n != 1 {
		t.Errorf("built %d times", n)
	}
	keys, _, err := s.loadMembers(t.Context(), row.id)
	if err != nil || len(keys) != 1 || keys[0] != core.MovieKey(1) || row.spec.Description != "third" || row.itemCount != 1 {
		t.Errorf("holds %v (%d) as %q, %v", keys, row.itemCount, row.spec.Description, err)
	}
	if len(c.ended) != 0 {
		t.Errorf("a build was ended: %v", <-c.ended)
	}
	// Built, it stays as it is, too.
	if sp, err = s.UpdateSpec(t.Context(), sp.ID, heldSpec("popular", "fourth")); err != nil || sp.Fill != nil || sp.ItemCount != 1 {
		t.Errorf("after the build %+v, %v", sp, err)
	}
	if n := c.count(); n != 1 {
		t.Errorf("built %d times", n)
	}
}

// A new rule ends the build of the old one, whose list nobody will see. What the
// collection had is shown until the new list is there.
func TestANewRuleEndsTheOlderBuild(t *testing.T) {
	s, c := newHeldService(t)
	sp := heldSpec("popular", "")
	sp.Sources = []core.CollectionSource{{Kind: "titles", Keys: []string{core.MovieKey(2).String()}}}
	saved, err := s.CreateSpec(t.Context(), sp)
	if err != nil || saved.ItemCount != 1 {
		t.Fatalf("%+v, %v", saved, err)
	}
	answerSavesAtOnce(t)
	if _, err := s.UpdateSpec(t.Context(), saved.ID, heldSpec("popular", "")); err != nil {
		t.Fatal(err)
	}
	if list := <-c.asks; list != "popular" {
		t.Fatal(list)
	}
	got, err := s.UpdateSpec(t.Context(), saved.ID, heldSpec("top_rated", ""))
	if err != nil {
		t.Fatal(err)
	}
	if err := <-c.ended; err != errBuildSuperseded {
		t.Errorf("the older build ended with %v", err)
	}
	if list := <-c.asks; list != "top_rated" {
		t.Fatal(list)
	}
	if got.ItemCount != 1 || got.LastBuiltAt == nil || got.Fill == nil || !got.Fill.Running {
		t.Errorf("while it is built: %+v", got)
	}
	close(c.give)
	row := waitBuilt(t, s, saved.ID)
	if keys, _, err := s.loadMembers(t.Context(), row.id); err != nil || len(keys) != 1 || keys[0] != core.MovieKey(2) {
		t.Errorf("holds %v, %v", keys, err)
	}
	if s.recentlyFailed(buildKey{row.id, membershipKey(heldSpec("popular", ""))}) {
		t.Error("the ended build counts as a failure")
	}
}

// Whoever changes a rule and takes it back at once gets the list of the rule that holds.
func TestARuleTakenBackIsBuilt(t *testing.T) {
	s, c := newHeldService(t)
	answerSavesAtOnce(t)
	sp, err := s.CreateSpec(t.Context(), heldSpec("popular", ""))
	if err != nil {
		t.Fatal(err)
	}
	<-c.asks
	for _, list := range []string{"top_rated", "popular"} {
		if _, err := s.UpdateSpec(t.Context(), sp.ID, heldSpec(list, "")); err != nil {
			t.Fatal(err)
		}
	}
	close(c.give)
	row := waitBuilt(t, s, sp.ID)
	if keys, _, err := s.loadMembers(t.Context(), row.id); err != nil || len(keys) != 1 || keys[0] != core.MovieKey(1) {
		t.Errorf("holds %v, %v", keys, err)
	}
}

// Deleting a collection ends its build.
func TestDeletingACollectionEndsItsBuild(t *testing.T) {
	s, c := newHeldService(t)
	answerSavesAtOnce(t)
	sp, err := s.CreateSpec(t.Context(), heldSpec("popular", ""))
	if err != nil {
		t.Fatal(err)
	}
	<-c.asks
	if err := s.DeleteSpec(t.Context(), sp.ID); err != nil {
		t.Fatal(err)
	}
	if err := <-c.ended; err != errBuildSuperseded {
		t.Errorf("ended with %v", err)
	}
}

// A renamed collection's next refresh goes on from its list and doesn't read the library
// anew.
func TestARenamedCollectionIsRefreshedFromItsList(t *testing.T) {
	s, _ := newHeldService(t)
	sp := core.CollectionSpec{Name: "Films", MediaType: MediaMovie, Match: MatchAll, Refresh: RefreshDaily, Sort: "popularity", SortDesc: true, LocalOnly: true,
		Sources: []core.CollectionSource{{Kind: "catalog"}}}
	saved, err := s.CreateSpec(t.Context(), sp)
	if err != nil || saved.ItemCount != 2 {
		t.Fatalf("%+v, %v", saved, err)
	}
	refresh := func() error {
		row, err := s.rowByID(t.Context(), saved.ID)
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.refreshDelta(t.Context(), row)
		return err
	}
	if err := refresh(); err != nil {
		t.Fatalf("before: %v", err)
	}
	sp.Name = "All films"
	if _, err := s.UpdateSpec(t.Context(), saved.ID, sp); err != nil {
		t.Fatal(err)
	}
	if err := refresh(); err != nil {
		t.Errorf("after: %v", err)
	}
}

// Whoever saves a list again that failed has it tried at once.
func TestSavingAListThatFailedTriesItAgain(t *testing.T) {
	s, c := newHeldService(t)
	created, err := s.CreateSpecDeferred(t.Context(), heldSpec("popular", ""))
	if err != nil {
		t.Fatal(err)
	}
	row, err := s.rowByID(t.Context(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.noteBuild(row, row.buildKey(), nil, context.DeadlineExceeded, false)
	close(c.give)
	got, err := s.UpdateSpec(t.Context(), created.ID, heldSpec("popular", "text"))
	if err != nil {
		t.Fatal(err)
	}
	if got.Fill != nil || got.ItemCount != 1 || c.count() != 1 {
		t.Errorf("fill %+v, holds %d, tried %d times", got.Fill, got.ItemCount, c.count())
	}
}

// heldReads holds each evaluation at its start until it may go on.
type heldReads struct {
	begun chan struct{}
	goOn  chan struct{}
	now   atomic.Int32
	most  atomic.Int32
}

func holdReads(s *Service) *heldReads {
	h := &heldReads{begun: make(chan struct{}, 64), goOn: make(chan struct{})}
	s.librarySections = func(context.Context) map[int]core.MediaType {
		if n := h.now.Add(1); n > h.most.Load() {
			h.most.Store(n)
		}
		h.begun <- struct{}{}
		<-h.goOn
		h.now.Add(-1)
		return nil
	}
	return h
}

func filmsSpec(name string) core.CollectionSpec {
	return core.CollectionSpec{Name: name, MediaType: MediaMovie, Match: MatchAll, Refresh: RefreshDaily, Sort: "popularity", SortDesc: true, LocalOnly: true,
		Sources: []core.CollectionSource{{Kind: "catalog"}}}
}

// waitQueued waits until n builds have begun or wait for their turn.
func waitQueued(s *Service, h *heldReads, n int) {
	for {
		s.mu.Lock()
		waiting := len(s.turns.waiting)
		s.mu.Unlock()
		if waiting+len(h.begun) >= n {
			return
		}
		time.Sleep(time.Millisecond)
	}
}

// Ten collections saved at once are read one after the other, and all are stored.
func TestABundleIsBuiltOneAfterTheOther(t *testing.T) {
	s, _ := newHeldService(t)
	answerSavesAtOnce(t)
	h := holdReads(s)
	var ids []string
	for i := range 10 {
		sp, err := s.CreateSpec(t.Context(), filmsSpec(fmt.Sprint("Films ", i)))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, sp.ID)
	}
	waitQueued(s, h, 10)
	close(h.goOn)
	for _, id := range ids {
		if row := waitBuilt(t, s, id); row.itemCount != 2 {
			t.Errorf("%s holds %d", row.spec.Name, row.itemCount)
		}
	}
	if n := h.most.Load(); n != 1 {
		t.Errorf("%d builds at once", n)
	}
}

// Whoever opens a list whose build waits for its turn gets it beside the one that runs.
func TestAnOpenedListWaitsForNoOtherBuild(t *testing.T) {
	s, _ := newHeldService(t)
	answerSavesAtOnce(t)
	h := holdReads(s)
	var rows []*specRow
	for _, name := range []string{"First", "Second"} {
		sp, err := s.CreateSpec(t.Context(), filmsSpec(name))
		if err != nil {
			t.Fatal(err)
		}
		row, err := s.rowByID(t.Context(), sp.ID)
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
		waitQueued(s, h, len(rows))
	}
	opened := make(chan int, 1)
	go func() {
		ms, err := s.membersFor(core.WithReadRequest(t.Context()), rows[1], true)
		if err != nil {
			t.Error(err)
			opened <- 0
			return
		}
		opened <- len(ms.keys)
	}()
	<-h.begun
	<-h.begun // the opened one, while the first is still held
	h.goOn <- struct{}{}
	h.goOn <- struct{}{}
	if n := <-opened; n != 2 {
		t.Errorf("%d titles", n)
	}
	waitBuilt(t, s, rows[1].publicID())
	if n := len(h.begun); n != 0 {
		t.Errorf("%d more evaluations", n)
	}
}

// Whoever opens a list that is read but not stored yet has it at once.
func TestAnOpenedListIsNotWaitedForToBeStored(t *testing.T) {
	s, _ := newHeldService(t)
	answerSavesAtOnce(t)
	h := holdReads(s)
	sp, err := s.CreateSpec(t.Context(), filmsSpec("Films"))
	if err != nil {
		t.Fatal(err)
	}
	row, err := s.rowByID(t.Context(), sp.ID)
	if err != nil {
		t.Fatal(err)
	}
	<-h.begun
	tx, err := s.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(t.Context(), `UPDATE collections_specs SET last_built_at=last_built_at`); err != nil {
		t.Fatal(err)
	}
	h.goOn <- struct{}{}
	ms, err := s.membersFor(core.WithReadRequest(t.Context()), row, true)
	if err != nil || len(ms.keys) != 2 {
		t.Fatalf("%+v, %v", ms, err)
	}
	if now, err := s.rowByID(t.Context(), sp.ID); err != nil || !now.lastBuilt.IsZero() {
		t.Errorf("stored already, %v", err)
	}
	if n := len(h.begun); n != 0 {
		t.Errorf("%d more evaluations", n)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	waitBuilt(t, s, sp.ID)
}

// A refresh that waits for its turn lets the saves go first.
func TestARefreshStandsBackForASave(t *testing.T) {
	s, _ := newHeldService(t)
	var order []string
	take := func(name string, ctx context.Context) (*listBuild, chan func()) {
		b, _ := s.startList(ctx, buildKey{int64(len(name)), name})
		got := make(chan func(), 1)
		go func() {
			done, err := s.buildTurn(ctx, b)
			if err != nil {
				t.Error(err)
			}
			s.mu.Lock()
			order = append(order, name)
			s.mu.Unlock()
			got <- done
		}()
		return b, got
	}
	waiting := func(n int) {
		for {
			s.mu.Lock()
			have := len(s.turns.waiting)
			s.mu.Unlock()
			if have == n {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}
	_, running := take("running", t.Context())
	done := <-running
	_, refresh := take("refresh", standBack(t.Context()))
	waiting(1)
	gone, leave := context.WithCancel(t.Context())
	left, _ := s.startList(gone, buildKey{99, "left"})
	ended := make(chan error, 1)
	go func() { _, err := s.buildTurn(gone, left); ended <- err }()
	waiting(2)
	_, save := take("save", t.Context())
	waiting(3)
	leave()
	if err := <-ended; !errors.Is(err, context.Canceled) {
		t.Errorf("the ended build got %v", err)
	}
	done()
	(<-save)()
	(<-refresh)()
	if !slices.Equal(order, []string{"running", "save", "refresh"}) || s.turns.taken {
		t.Errorf("order %v, taken %v", order, s.turns.taken)
	}
}
