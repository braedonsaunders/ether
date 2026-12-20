package plex

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
)

const (
	pluginShelfReadTimeout           = 12 * time.Second
	pluginShelfFallbackAfter         = 3 * time.Second
	pluginShelfLastGoodTTL           = time.Minute
	pluginShelfLastGoodMaxEntries    = 16
	pluginShelfLastGoodMaxEntryBytes = 512 << 10
)

type pluginShelfSnapshot struct {
	rows    []frontend.Row
	expires time.Time
	until   time.Time
	checks  responseexpiry.Checks
}

type pluginShelfSnapshots struct {
	mu      sync.Mutex
	entries map[string]pluginShelfSnapshot
}

func (c *pluginShelfSnapshots) store(key string, snapshot pluginShelfSnapshot) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if snapshot.expires.IsZero() {
		delete(c.entries, key)
		return
	}
	if c.entries == nil {
		c.entries = make(map[string]pluginShelfSnapshot)
	}
	if _, exists := c.entries[key]; !exists && len(c.entries) >= pluginShelfLastGoodMaxEntries {
		var oldest string
		for k, entry := range c.entries {
			if oldest == "" || entry.expires.Before(c.entries[oldest].expires) {
				oldest = k
			}
		}
		delete(c.entries, oldest)
	}
	c.entries[key] = snapshot
}

type pluginShelfRead struct {
	done     chan struct{}
	cancel   context.CancelFunc
	waiters  int
	result   frontend.PluginShelfRows
	err      error
	until    time.Time
	checks   responseexpiry.Checks
	partial  bool
	retained []frontend.Row
}

// Share only source rows. Each response still applies its own page size,
// visibility and metadata rendering.
func (s *Server) readPluginShelfRows(ctx context.Context, pr *Request, sec Section, reader frontend.PluginLibraryRowsReader, candidates []string) (frontend.PluginShelfRows, bool, error) {
	rev, known, err := s.homeRevision(ctx, pr.User)
	if err != nil {
		return frontend.PluginShelfRows{}, false, err
	}
	dev := plexDevice(pr)
	dev.ID = ""
	dev.Language = rowtext.ContinueShelfLocale(dev.Language)
	deviceClass := frontend.NewHubContext(s.now(), dev.Product, dev.Platform, dev.DeviceName).Device
	hard, soft := s.homeStamps(ctx, pr, rev, "")
	// The library layout can curate Recently Added using the viewer's
	// recommendation model. Its revision can move independently of watch state.
	key := fmt.Sprintf("%d/%q/%q/%q/%d/%d/%q", sec.ID, deviceClass, dev.Language, hard.authorization, hard.kindSync, hard.recommendations, soft)
	var snapshot pluginShelfSnapshot
	if known {
		s.pluginShelfLastGood.mu.Lock()
		snapshot = s.pluginShelfLastGood.entries[key]
		s.pluginShelfLastGood.mu.Unlock()
	}
	valid := func() bool {
		now := s.now()
		return now.Before(snapshot.expires) && responseexpiry.Valid(snapshot.until, now) && snapshot.checks.Valid(ctx)
	}
	useSnapshot := func() frontend.PluginShelfRows {
		responseexpiry.Note(ctx, snapshot.until)
		responseexpiry.From(ctx).Depend(snapshot.checks)
		return frontend.PluginShelfRows{Rows: snapshot.rows}
	}
	// Screen variants differ in paging and metadata. They can share the same
	// complete plugin rows under the screen's viewer and publication stamp.
	// A library visit must still reach the owner-open hook while the home
	// screen is assembling the same section's rows.
	ownerOpen := frontend.IsPluginLibraryOpen(ctx) && pr.User != nil && pr.User.IsOwner
	if len(candidates) == 0 && s.getHost().PageFreshness != nil && !ownerOpen && valid() {
		return useSnapshot(), false, nil
	}
	canFallback := slices.ContainsFunc(snapshot.rows, func(row frontend.Row) bool { return matchHubID(row.ID, candidates) }) && valid()
	readKey := key
	if !known {
		// Without a source revision we can only establish a shared scope
		// within this request. A device ID says nothing about source freshness.
		readKey += fmt.Sprintf("/request:%p", pr)
	}
	if ownerOpen {
		readKey += "/open"
	}
	read, err := s.startPluginShelfRead(ctx, readKey, func(work context.Context, read *pluginShelfRead) {
		work, expiry, _ := responseexpiry.Fork(work)
		var pending atomic.Bool
		work = frontend.WithHomeWorkPending(work, func() { pending.Store(true) })
		result, err := reader.PluginLibraryRows(s.exp().NoProviderWait(work), pr.User, dev, sec.IDString(), "")
		if err == nil {
			err = work.Err()
		}
		read.result, read.err = result, err
		read.until, read.checks = expiry.Until(), expiry.Checks()
		read.partial = pending.Load() || expiry.Partial()
		if known && err == nil && !read.partial && !result.ScanTruncated {
			read.retained = retainPluginShelfRows(result.Rows)
		}
	}, func(read *pluginShelfRead) {
		if known {
			switch {
			case read.err == nil && !read.partial && !read.result.ScanTruncated:
				if read.retained != nil {
					s.pluginShelfLastGood.store(key, pluginShelfSnapshot{
						rows: read.retained, expires: s.now().Add(pluginShelfLastGoodTTL), until: read.until, checks: read.checks,
					})
				} else {
					s.pluginShelfLastGood.store(key, pluginShelfSnapshot{})
				}
			case read.err != nil && pluginShelfErrorStatus(read.err) != http.StatusServiceUnavailable:
				s.pluginShelfLastGood.store(key, pluginShelfSnapshot{})
			}
		}
	})
	if err != nil {
		if errors.Is(err, frontend.ErrNotAvailable) && canFallback && ctx.Err() == nil {
			return useSnapshot(), true, nil
		}
		return frontend.PluginShelfRows{}, false, err
	}
	defer s.releasePluginShelfRead(readKey, read)
	var fallback <-chan time.Time
	if canFallback {
		timer := time.NewTimer(pluginShelfFallbackAfter)
		defer timer.Stop()
		fallback = timer.C
	}
	for {
		select {
		case <-ctx.Done():
			return frontend.PluginShelfRows{}, false, ctx.Err()
		case <-fallback:
			fallback = nil
			if ctx.Err() == nil && valid() {
				return useSnapshot(), true, nil
			}
		case <-read.done:
			if err := ctx.Err(); err != nil {
				return frontend.PluginShelfRows{}, false, err
			}
			if read.err == nil {
				responseexpiry.Note(ctx, read.until)
				responseexpiry.From(ctx).Depend(read.checks)
				if read.partial {
					frontend.ReportHomeWorkPending(ctx)
				}
				return read.result, read.partial, nil
			}
			if fallback != nil && valid() &&
				pluginShelfErrorStatus(read.err) == http.StatusServiceUnavailable {
				s.log.Warn("using last plugin shelf rows", "section", sec.ID, "err", read.err)
				return useSnapshot(), true, nil
			}
			return frontend.PluginShelfRows{}, false, read.err
		}
	}
}

// Share one bounded read for each key. Distinct libraries can read their
// shelves independently.
func (s *Server) startPluginShelfRead(ctx context.Context, key string, load func(context.Context, *pluginShelfRead), publish func(*pluginShelfRead)) (*pluginShelfRead, error) {
	s.pluginShelfReadsMu.Lock()
	defer s.pluginShelfReadsMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.pluginShelvesClosed {
		return nil, context.Canceled
	}
	if read := s.pluginShelfReads[key]; read != nil {
		read.waiters++
		return read, nil
	}
	work, cancel := context.WithTimeout(frontend.DetachQueryStats(context.WithoutCancel(ctx)), pluginShelfReadTimeout)
	read := &pluginShelfRead{done: make(chan struct{}), cancel: cancel, waiters: 1}
	if s.pluginShelfReads == nil {
		s.pluginShelfReads = make(map[string]*pluginShelfRead)
	}
	s.pluginShelfReads[key] = read
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer cancel()
		if s.ctx != nil {
			stop := context.AfterFunc(s.ctx, cancel)
			defer stop()
		}
		load(reqmemo.With(frontend.WithFreshRequestMemo(work)), read)

		s.pluginShelfReadsMu.Lock()
		if s.pluginShelfReads[key] == read {
			if work.Err() == nil {
				publish(read)
			}
			delete(s.pluginShelfReads, key)
		}
		close(read.done)
		s.pluginShelfReadsMu.Unlock()
	}()
	return read, nil
}

func (s *Server) releasePluginShelfRead(key string, read *pluginShelfRead) {
	s.pluginShelfReadsMu.Lock()
	defer s.pluginShelfReadsMu.Unlock()
	read.waiters--
	if read.waiters == 0 && s.pluginShelfReads[key] == read {
		delete(s.pluginShelfReads, key)
		read.cancel()
	}
}

func retainPluginShelfRows(rows []frontend.Row) []frontend.Row {
	retained := []frontend.Row{}
	budget := pluginShelfLastGoodMaxEntryBytes
	for _, row := range rows {
		if row.ScanTruncated {
			return nil
		}
		items := pluginShelfTitles(row)
		if len(items) == 0 {
			continue
		}
		// Allow for spare capacity in the retained row slice. Copy the item
		// slice so a short shelf cannot hold a larger producer buffer alive.
		budget -= 2*int(reflect.TypeFor[frontend.Row]().Size()) + len(row.ID) + len(row.Title)
		budget -= len(items) * int(reflect.TypeFor[frontend.Title]().Size())
		chargeShelfFields(reflect.ValueOf(row.Layout.Present), &budget)
		for i := 0; i < len(items) && budget >= 0; i++ {
			chargeShelfFields(reflect.ValueOf(&items[i]).Elem(), &budget)
		}
		if budget < 0 {
			return nil
		}
		kept := frontend.Row{ID: row.ID, Title: row.Title, TitleMessage: row.TitleMessage, Items: slices.Clone(items)}
		kept.Layout.Present = row.Layout.Present
		retained = append(retained, kept)
	}
	return retained
}

// Charge the referenced fields in the title, including metadata omitted by
// its JSON representation. Inline storage is charged by the parent.
func chargeShelfFields(v reflect.Value, budget *int) {
	switch v.Kind() {
	case reflect.String:
		*budget -= v.Len()
	case reflect.Struct:
		if v.Type() == reflect.TypeFor[time.Time]() {
			return // time values share their location data
		}
		for i := 0; i < v.NumField() && *budget >= 0; i++ {
			chargeShelfFields(v.Field(i), budget)
		}
	case reflect.Slice:
		*budget -= v.Cap() * int(v.Type().Elem().Size())
		v = v.Slice(0, v.Cap())
		for i := 0; i < v.Len() && *budget >= 0; i++ {
			chargeShelfFields(v.Index(i), budget)
		}
	case reflect.Map:
		// Allow for bucket overhead as well as the inline keys and values.
		*budget -= v.Len() * (int(v.Type().Key().Size()+v.Type().Elem().Size()) + 32)
		for it := v.MapRange(); *budget >= 0 && it.Next(); {
			chargeShelfFields(it.Key(), budget)
			chargeShelfFields(it.Value(), budget)
		}
	case reflect.Pointer:
		if !v.IsNil() {
			*budget -= int(v.Type().Elem().Size())
			chargeShelfFields(v.Elem(), budget)
		}
	}
}

// Surface rows have a dedicated renderer and never become shelf item hubs.
func pluginShelfTitles(row frontend.Row) []frontend.Title {
	if row.Layout.Present.Surface != nil {
		return nil
	}
	if len(row.Items) > 0 {
		return row.Items
	}
	var items []frontend.Title
	for _, entry := range row.Entries {
		if entry.Title != nil {
			items = append(items, *entry.Title)
		}
	}
	return items
}
