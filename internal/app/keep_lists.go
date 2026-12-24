package app

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/keep"
)

// What Keep calls the source of a list: one of these and its id.
const (
	keptCollection = "collection:"
	keptWatchlist  = "watchlist:"
)

var errListSource = errors.New("unknown source of a list")

func keptListSource(kind string, id int64) string { return kind + strconv.FormatInt(id, 10) }

// readStoredList reads what the list at source has. It asks nobody.
func (a *App) readStoredList(ctx context.Context, source string) (keep.ListReading, error) {
	kind, number, _ := strings.Cut(source, ":")
	id, err := strconv.ParseInt(number, 10, 64)
	if err != nil || id <= 0 {
		return keep.ListReading{}, errListSource
	}
	switch kind + ":" {
	case keptCollection:
		return a.storedCollection(ctx, id)
	case keptWatchlist:
		return a.storedWatchlist(ctx, id)
	}
	return keep.ListReading{}, errListSource
}

func (a *App) storedCollection(ctx context.Context, id int64) (keep.ListReading, error) {
	l, err := a.collections.ReadStoredList(ctx, id)
	if err != nil {
		return keep.ListReading{}, err
	}
	mark := strconv.FormatInt(l.Built, 10)
	switch {
	case l.Partial: // what it lacks is no news
		mark = ""
	case l.ByHand && len(l.Titles) == 0: // a build that finds it empty again keeps its time
		mark = markOfNow()
	}
	return keep.ListReading{Titles: l.Titles, Stamp: keep.ListStamp{l.Origin: mark}, Settled: !l.Partial}, nil
}

// markOfNow is the mark of what is each time as it is now.
func markOfNow() string { return strconv.FormatInt(time.Now().UnixNano(), 10) }

func (a *App) storedWatchlist(ctx context.Context, viewer int64) (keep.ListReading, error) {
	l, err := a.watchlist.ReadStoredList(ctx, viewer)
	if err != nil {
		return keep.ListReading{}, err
	}
	out := keep.ListReading{Titles: l.Titles, Stamp: keep.ListStamp{}, Settled: len(l.Sources) == 0}
	if out.Settled { // it is only here, and each time as it is now
		out.Stamp["ether"] = markOfNow()
	}
	for _, s := range l.Sources {
		out.Stamp[s.Name+" "+s.Account] = s.Mark
	}
	return out, nil
}

// keptLooks are the sources of lists that changed and are still to be told to Keep.
type keptLooks struct {
	mu      sync.Mutex
	sources map[string]bool // not nil while somebody tells of them
}

// lookAtKeptList has Keep read a list soon, because something changed there. It
// waits for nothing: without it the list is read by the hour. However much happens,
// one goroutine tells of it, and once of a source that changes again meanwhile.
func (a *App) lookAtKeptList(source string) {
	if a.keepRunner.Store == nil {
		return
	}
	looks := &a.keepLooks
	looks.mu.Lock()
	defer looks.mu.Unlock()
	if looks.sources != nil {
		looks.sources[source] = true
		return
	}
	looks.sources = map[string]bool{source: true}
	if !a.background.Start(a.tellKeptLooks) {
		looks.sources = nil // the server stops
	}
}

func (a *App) tellKeptLooks(ctx context.Context) {
	for {
		source, ok := a.keepLooks.next(ctx.Err() != nil)
		if !ok {
			return
		}
		look, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := a.keepRunner.Store.LookAtList(look, source)
		cancel()
		if err != nil && ctx.Err() == nil {
			a.log.Warn("keep: could not have a list read", "source", source, "err", err)
		}
	}
}

// next takes a source, or ends the telling when there is none or it is to stop.
func (l *keptLooks) next(stop bool) (string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !stop {
		for source := range l.sources {
			delete(l.sources, source)
			return source, true
		}
	}
	l.sources = nil
	return "", false
}

// keptCollectionBuilt is told of every build. Those that come with Ether have
// names for ids, and are no lists.
func (a *App) keptCollectionBuilt(ev collections.RebuildEvent) {
	if id, err := strconv.ParseInt(ev.CollectionID, 10, 64); err == nil {
		a.lookAtKeptList(keptListSource(keptCollection, id))
	}
}
