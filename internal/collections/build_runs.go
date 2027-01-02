package collections

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
)

// A build of a large library takes a while and a lot of reading. What it makes depends
// only on what decides the members (membershipKey), so a save of a name, a description or
// a picture leaves it alone and starts no other, and a save of a rule ends it.

// buildKey names the builds of a row that give the same list.
func (r *specRow) buildKey() buildKey { return buildKey{r.id, membershipKey(r.spec)} }

// buildRun is a build that runs.
type buildRun struct {
	members string // its buildKey's spec
	end     context.CancelCauseFunc
	ended   bool // by a save
}

// renameTries is how often a build that is ready looks again at a collection that is
// being renamed.
const renameTries = 5

// runBuild lets a save end the build of row that runs with the returned context.
func (s *Service) runBuild(ctx context.Context, row *specRow) (context.Context, func()) {
	ctx, end := context.WithCancelCause(ctx)
	run := &buildRun{members: row.buildKey().spec, end: end}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.builds == nil {
		s.builds = make(map[int64][]*buildRun)
	}
	s.builds[row.id] = append(s.builds[row.id], run)
	return ctx, func() {
		s.mu.Lock()
		left := slices.DeleteFunc(s.builds[row.id], func(r *buildRun) bool { return r == run })
		if s.builds[row.id] = left; len(left) == 0 {
			delete(s.builds, row.id)
		}
		s.mu.Unlock()
		end(nil)
	}
}

// endBuilds ends the builds of a collection that were for other members than it has now.
func (s *Service) endBuilds(id int64, members string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, run := range s.builds[id] {
		if run.members != members {
			run.ended = true
			run.end(errBuildSuperseded)
		}
	}
}

// beingBuilt reports whether row's list is being built. One that failed and rests is
// not: whoever saves it again has it tried at once.
func (s *Service) beingBuilt(row *specRow) bool {
	members := row.buildKey().spec
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.ContainsFunc(s.builds[row.id], func(r *buildRun) bool { return r.members == members && !r.ended })
}

// renamed returns row as it is stored now when it was changed since, but not in what
// decides its members.
func (s *Service) renamed(ctx context.Context, row *specRow) (*specRow, bool) {
	current, err := s.rowByID(ctx, idString(row.id))
	if err != nil || current.rawSpec == row.rawSpec || current.buildKey() != row.buildKey() {
		return nil, false
	}
	return current, true
}

// listBuild is a build whose list others may wait for. ready is closed when the list is
// evaluated, before it is stored, or when there will be none.
type listBuild struct {
	key       buildKey
	standBack bool // a refresh, which waits for the saves
	hasTurn   bool // see buildTurns
	ready     chan struct{}
	members   *memberSet
	err       error
}

type standBackKey struct{}

// standBack marks the builds under ctx as refreshes that nobody waits for.
func standBack(ctx context.Context) context.Context {
	return context.WithValue(ctx, standBackKey{}, true)
}

// startList announces the build that runs for bk. The returned func says how it ended.
func (s *Service) startList(ctx context.Context, bk buildKey) (*listBuild, func(*memberSet, error)) {
	b := &listBuild{key: bk, standBack: ctx.Value(standBackKey{}) != nil, ready: make(chan struct{})}
	s.mu.Lock()
	if s.lists == nil {
		s.lists = make(map[buildKey]*listBuild)
	}
	s.lists[bk] = b
	s.mu.Unlock()
	return b, func(ms *memberSet, err error) {
		if ms != nil && ms.deferredKeys {
			ms = nil
		}
		s.listReady(b, ms, err)
		s.mu.Lock()
		if s.lists[bk] == b {
			delete(s.lists, bk)
		}
		s.mu.Unlock()
	}
}

// listBeingBuilt is the build that runs for bk, if there is one.
func (s *Service) listBeingBuilt(bk buildKey) *listBuild {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lists[bk]
}

// listReady gives b's list to those who wait for it. Only the first call counts.
func (s *Service) listReady(b *listBuild, ms *memberSet, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-b.ready:
	default:
		b.members, b.err = ms, err
		close(b.ready)
	}
}

// Each build that reads the catalogue holds a part of it. So one runs after the other:
// first those that belong to a save, then the refreshes. Whoever opens a list doesn't
// stand in that queue: its build runs beside the one whose turn it is.
type buildTurns struct {
	taken   bool
	waiting []*turnWait
	openers map[buildKey]int
}

type turnWait struct {
	build  *listBuild
	beside bool // goes without the turn
	begin  chan struct{}
}

// readsCatalogue reports whether a list is chosen from the whole catalogue.
func readsCatalogue(sp core.CollectionSpec) bool {
	return slices.ContainsFunc(sp.Sources, func(src core.CollectionSource) bool { return src.Kind == "catalog" })
}

// buildTurn waits until b may read the catalogue. done gives the turn to the next one.
func (s *Service) buildTurn(ctx context.Context, b *listBuild) (done func(), err error) {
	t := &s.turns
	s.mu.Lock()
	b.hasTurn = false
	if t.openers[b.key] > 0 {
		s.mu.Unlock()
		return func() {}, nil
	}
	if !t.taken {
		t.taken, b.hasTurn = true, true
		s.mu.Unlock()
		return s.nextTurn, nil
	}
	w := &turnWait{build: b, begin: make(chan struct{})}
	t.waiting = append(t.waiting, w)
	s.mu.Unlock()
	resume := core.PauseProgress(ctx)
	select {
	case <-w.begin:
		resume()
		if w.beside {
			return func() {}, nil
		}
		return s.nextTurn, nil
	case <-ctx.Done():
	}
	s.mu.Lock()
	i := slices.Index(t.waiting, w)
	if i >= 0 {
		t.waiting = slices.Delete(t.waiting, i, i+1)
	}
	s.mu.Unlock()
	if i < 0 && !w.beside {
		s.nextTurn() // it came just now
	}
	return nil, context.Cause(ctx)
}

func (s *Service) nextTurn() {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := &s.turns
	if len(t.waiting) == 0 {
		t.taken = false
		return
	}
	i := max(slices.IndexFunc(t.waiting, func(w *turnWait) bool { return !w.build.standBack }), 0)
	w := t.waiting[i]
	t.waiting = slices.Delete(t.waiting, i, i+1)
	w.build.hasTurn = true
	close(w.begin)
}

// hasTurnKey marks the work of a build that has the turn.
type hasTurnKey struct{}

// opening says that somebody waits for bk's list, until the returned func is called.
func (s *Service) opening(bk buildKey) (done func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := &s.turns
	if t.openers == nil {
		t.openers = make(map[buildKey]int)
	}
	t.openers[bk]++
	t.waiting = slices.DeleteFunc(t.waiting, func(w *turnWait) bool {
		if w.build.key != bk {
			return false
		}
		w.beside = true
		close(w.begin)
		return true
	})
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if t.openers[bk]--; t.openers[bk] == 0 {
			delete(t.openers, bk)
		}
	}
}
