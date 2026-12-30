package stream

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/archive"
	"github.com/braedonsaunders/ether/internal/archive/archivetest"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/segcache"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
	"github.com/braedonsaunders/ether/internal/yenc"
)

const (
	fillPart  = 100_000
	fillParts = 40
	fillSize  = (fillParts-1)*fillPart + 777
)

// fillFetcher serves previews apart from ordinary reads, like the real one.
type fillFetcher struct {
	*fakeFetcher
	mu     sync.Mutex
	asked  []string
	answer func(ctx context.Context, id string) error // instead of the article, nil or a nil error: the article
	change func(*core.ArticlePart)
	begins func() // before the last question
}

func (f *fillFetcher) PreviewArticle(ctx context.Context, id string, _ []string, may func() error) ([]byte, core.ArticlePart, core.PreviewCost, error) {
	f.mu.Lock()
	f.asked = append(f.asked, id)
	answer, change := f.answer, f.change
	f.mu.Unlock()
	if f.begins != nil {
		f.begins()
	}
	if err := may(); err != nil {
		return nil, core.ArticlePart{}, core.PreviewCost{}, err
	}
	cost := core.PreviewCost{Requests: 1, Received: 1000}
	if answer != nil {
		if err := answer(ctx, id); err != nil {
			return nil, core.ArticlePart{}, cost, err
		}
	}
	f.fakeFetcher.mu.Lock()
	a := f.articles[id]
	f.fakeFetcher.mu.Unlock()
	a.part.CRCChecked = true
	if change != nil {
		change(&a.part)
	}
	if err := core.ArticleValidator(ctx)(a.data, a.part); err != nil {
		return nil, core.ArticlePart{}, cost, fmt.Errorf("%w: %w", core.ErrArticleCorrupt, err)
	}
	cost.Received = int64(len(a.data))
	return bytes.Clone(a.data), a.part, cost, nil
}

// fillShare is the disk cache, whose answers to an offer a test can replace.
type fillShare struct {
	*segcache.Cache
	mu       sync.Mutex
	put      func(n int) error // of the nth offer
	offers   []string
	looks    atomic.Int32 // records read
	unread   error        // instead of them
	promoted []int
}

func (c *fillShare) ReadPreviewSegment(id string, slot int) ([]byte, error) {
	c.looks.Add(1)
	if c.unread != nil {
		return nil, c.unread
	}
	return c.Cache.ReadPreviewSegment(id, slot)
}

func (c *fillShare) PutPreviewParts(ctx context.Context, id string, slot int, tag [8]byte, head, data []byte) error {
	c.mu.Lock()
	c.offers = append(c.offers, string(head)+string(data))
	put, n := c.put, len(c.offers)
	c.mu.Unlock()
	if put != nil {
		if err := put(n); err != nil {
			return err
		}
	}
	return c.Cache.PutPreviewParts(ctx, id, slot, tag, head, data)
}

func (c *fillShare) PromotePreview(id string, slot int, tag [8]byte) bool {
	if !c.Cache.PromotePreview(id, slot, tag) {
		return false
	}
	c.promoted = append(c.promoted, slot)
	return true
}

type fillRig struct {
	t    *testing.T
	f    *fillFetcher
	disk *fillShare
	e    *Engine
	src  *source
	doc  []byte
	data []byte
	log  bytes.Buffer
}

// openDisk is the cache as it is while the film plays.
func openDisk(t *testing.T, dir string) *segcache.Cache {
	t.Helper()
	disk, err := segcache.Open(dir, 1<<30, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { disk.Close() })
	if err := disk.Account(t.Context()); err != nil { // previews go by the measured room
		t.Fatal(err)
	}
	if err := disk.Pin("film", "playback:live"); err != nil {
		t.Fatal(err)
	}
	return disk
}

func (r *fillRig) open(dir string) {
	r.t.Helper()
	r.disk = &fillShare{Cache: openDisk(r.t, dir)}
	r.e = New(r.f, r.disk, Options{HotBufferBytes: 1 << 20, ReadAheadMin: 1, ReadAheadMax: 1, FillPreviews: true}, slog.New(slog.NewTextHandler(&r.log, nil)))
	r.t.Cleanup(func() { r.e.Close() })
	r.src = openSource(r.t, r.e, "film", r.doc).(*source)
}

func newFillRig(t *testing.T) *fillRig {
	t.Helper()
	r := &fillRig{t: t, f: &fillFetcher{fakeFetcher: newFakeFetcher()}, data: mkvBytes(7, fillSize)}
	r.doc = post(t, r.f.fakeFetcher, fillPart, postFile{name: "film.mkv", data: r.data})
	r.open(t.TempDir())
	r.watch(0, 1) // only a play makes the folder of a release
	return r
}

// watch plays whole parts and waits until they are written.
func (r *fillRig) watch(part, n int64) {
	r.t.Helper()
	buf := make([]byte, min(n*fillPart, fillSize-part*fillPart))
	if got, err := r.src.ReadAtPrefetchContext(r.t.Context(), buf, part*fillPart); got != len(buf) || err != nil {
		r.t.Fatalf("%d bytes, %v", got, err)
	}
	if !bytes.Equal(buf, r.data[part*fillPart:][:len(buf)]) {
		r.t.Fatal("wrong bytes for the play")
	}
	synctest.Wait()
}

// fill asks for bytes of the film once the gap since the last call is over.
func (r *fillRig) fill(off, n int64) (core.PreviewCost, error) {
	time.Sleep(previewGap)
	return r.src.FillPreview(r.t.Context(), off, n)
}

func (r *fillRig) asked() (parts []int) {
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	for _, id := range r.f.asked {
		for i := range fillParts {
			if id == postID("film.mkv", i+1) {
				parts = append(parts, i)
			}
		}
	}
	return parts
}

func (r *fillRig) wantAsked(parts ...int) {
	r.t.Helper()
	if got := r.asked(); !slices.Equal(got, parts) {
		r.t.Errorf("asked for the parts %v, want %v", got, parts)
	}
}

func (r *fillRig) wantHeld(off, n int64) {
	r.t.Helper()
	buf := make([]byte, n)
	if got, err := r.src.ReadHeldAtContext(r.t.Context(), buf, off); int64(got) != n || err != nil || !bytes.Equal(buf, r.data[off:off+n]) {
		r.t.Errorf("%d of %d bytes held from %d, %v", got, n, off, err)
	}
}

func fillTest(t *testing.T, test func(r *fillRig)) {
	synctest.Test(t, func(t *testing.T) { test(newFillRig(t)) })
}

func TestPreviewFillLoadsWhatIsMissing(t *testing.T) {
	fillTest(t, func(r *fillRig) {
		t := r.t
		calls := r.f.totalCalls()
		cost, err := r.fill(10*fillPart+7, 2*fillPart)
		if err != nil || cost.Requests != 3 || cost.Received != 3*fillPart {
			t.Fatalf("%+v, %v", cost, err)
		}
		r.wantAsked(10, 11, 12)
		r.wantHeld(10*fillPart, 3*fillPart)
		if _, err := r.src.FillPreview(t.Context(), 20*fillPart, 1); core.SourceRetryAt(err) != time.Now().Add(previewGap) {
			t.Errorf("the next call at once: %v", err)
		}
		if n := r.f.totalCalls() - calls; n != 0 {
			t.Errorf("%d articles went through ordinary reads", n)
		}

		// Around what is here, and the end of the film.
		r.watch(21, 1)
		if cost, err := r.fill(20*fillPart, 3*fillPart); err != nil || cost.Requests != 2 {
			t.Errorf("%+v, %v", cost, err)
		}
		if _, err := r.fill(fillSize-10, 100); err != nil {
			t.Error(err)
		}
		r.wantAsked(10, 11, 12, 20, 22, 39)
		r.wantHeld(20*fillPart, 3*fillPart)
		r.wantHeld(fillSize-777, 777)
		if cost, err := r.fill(10*fillPart, 3*fillPart); err != nil || cost != (core.PreviewCost{}) {
			t.Errorf("all is here: %+v, %v", cost, err)
		}

		// A play finds them on the disk. What went out to it is a preview's no more.
		calls = r.f.totalCalls()
		r.watch(10, 3)
		if n := r.f.totalCalls() - calls; n != 0 {
			t.Errorf("the play loaded %d of them again", n)
		}
		for _, c := range []struct {
			off, n int64
			want   []int
		}{
			{12 * fillPart, 0, nil},
			{12 * fillPart, -1, nil},
			{30 * fillPart, fillPart, nil},
			{10*fillPart + 5, 1, []int{10}},
			{10 * fillPart, fillPart, nil},
			{12*fillPart - 1, fillPart, []int{11, 12}},
			{38 * fillPart, 10 * fillPart, []int{39}},
			{0, fillSize, []int{20, 22}},
			{0, fillSize, nil},
		} {
			r.disk.promoted = nil
			r.src.DeliveredToPlay(c.off, c.n)
			if !slices.Equal(r.disk.promoted, c.want) {
				t.Errorf("%d bytes from %d on: %v given back, want %v", c.n, c.off, r.disk.promoted, c.want)
			}
		}
	})
}

// What a play loads at the moment is left to it.
func TestPreviewFillLeavesThePlaysArticles(t *testing.T) {
	fillTest(t, func(r *fillRig) {
		t := r.t
		r.f.fakeFetcher.mu.Lock()
		r.f.latency = time.Hour
		r.f.fakeFetcher.mu.Unlock()
		ctx, stop := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = r.src.ReadAtPrefetchContext(ctx, make([]byte, fillPart), 11*fillPart)
		}()
		synctest.Wait()
		if cost, err := r.fill(11*fillPart, fillPart); err != nil || cost != (core.PreviewCost{}) || r.src.HeldFrom(11*fillPart, 1) != 0 {
			t.Errorf("%+v, %v", cost, err)
		}
		if cost, err := r.fill(10*fillPart, 3*fillPart); err != nil || cost.Requests != 2 {
			t.Errorf("%+v, %v", cost, err)
		}
		r.wantAsked(10, 12)
		stop()
		<-done
	})
}

// A mark is given up for good where its articles are of no use, and nobody else hears
// of that.
func TestPreviewFillEndsAMark(t *testing.T) {
	fail := func(err error) func(*fillRig) {
		return func(r *fillRig) { r.f.answer = func(context.Context, string) error { return err } }
	}
	header := func(change func(*core.ArticlePart)) func(*fillRig) {
		return func(r *fillRig) { r.f.change = change }
	}
	for _, tc := range []struct {
		name   string
		before func(*fillRig)
		asked  bool
	}{
		{"missing", fail(fmt.Errorf("gone: %w", core.ErrArticleMissing)), true},
		{"damaged", fail(fmt.Errorf("bad: %w", core.ErrArticleCorrupt)), true},
		{"of another part", header(func(p *core.ArticlePart) { p.Part, p.Begin, p.End = 13, p.Begin+fillPart, p.End+fillPart }), true},
		{"of another file", header(func(p *core.ArticlePart) { p.FileSize *= 3 }), true},
		{"of a post with fewer parts", header(func(p *core.ArticlePart) { p.Total = p.Part }), true},
		{"of a film with another name", header(func(p *core.ArticlePart) { p.Name = "other.mkv" }), true},
		{"without a checksum", header(func(p *core.ArticlePart) { p.CRCChecked = false }), true},
		{"without a range", header(func(p *core.ArticlePart) { p.Begin, p.End = 0, 0 }), true},
		{"without a size", header(func(p *core.ArticlePart) { p.FileSize = 0 }), true},
		{"not listed", func(r *fillRig) {
			pf := r.src.plan.vols[0]
			pf.mu.Lock()
			pf.slots[11].msgID = ""
			pf.mu.Unlock()
		}, false},
		{"a record of something else in its place", func(r *fillRig) {
			if err := r.disk.Put("film", 11, bytes.Repeat([]byte("x"), 500)); err != nil {
				r.t.Fatal(err)
			}
		}, false},
		{"a repaired stretch", func(r *fillRig) {
			if err := r.disk.Put("film", 11, encodeSegment(&segData{begin: 11 * fillPart, data: r.data[11*fillPart:][:2*fillPart], fileSize: fillSize, total: fillParts,
				name: "film.mkv", rangeExact: true, repairedSpan: true})); err != nil {
				r.t.Fatal(err)
			}
		}, false},
		{"a joined timeline", func(r *fillRig) { r.src.plan.spans = []clipSpan{{}} }, false},
		{"a disc in an encrypted archive", func(r *fillRig) { r.src.plan.sub = []subRange{{}} }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fillTest(t, func(r *fillRig) {
				var told atomic.Int32
				r.e.opts.OnMissing = func(string, string) { told.Add(1) }
				tc.before(r)
				pf := r.src.plan.vols[0]
				size, known := pf.Size(), pf.slotKnown(11)
				if _, err := r.fill(11*fillPart, fillPart); !errors.Is(err, errors.ErrUnsupported) {
					r.t.Errorf("%v", err)
				}
				if n := r.disk.looks.Load(); n > 1 {
					r.t.Errorf("the record was read %d times", n)
				}
				if tc.asked {
					r.wantAsked(11)
				} else {
					r.wantAsked()
				}
				if pf.Size() != size || pf.slotKnown(11) != known || len(r.disk.offers) != 0 {
					r.t.Error("the index or the disk took it")
				}
				if n := r.e.Stats().Missing; n != 0 || told.Load() != 0 {
					r.t.Error("the release is blamed")
				}
				if tc.name == "missing" || tc.name == "damaged" {
					r.watch(11, 1) // a play gets it all the same
				}
			})
		})
	}
}

// Without leave nothing is asked for.
func TestPreviewFillStaysAway(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before func(*fillRig)
		after  func(*fillRig) // and then it goes on
		want   error
	}{
		{"off", func(r *fillRig) { r.e.opts.FillPreviews = false }, func(r *fillRig) { r.e.opts.FillPreviews = true }, core.ErrNotAvailable},
		{"no such cache", func(r *fillRig) { r.e.cache = struct{ core.SegmentCache }{r.disk} }, func(r *fillRig) { r.e.cache = r.disk }, core.ErrNotAvailable},
		{"nobody plays the film", func(r *fillRig) { r.disk.Unpin("film", "playback:live") }, func(r *fillRig) { _ = r.disk.Pin("film", "playback:live") }, core.ErrPreviewBusy},
		{"the disk rests", func(r *fillRig) { r.e.disk.until = time.Now().Add(time.Hour) }, func(r *fillRig) { r.e.disk.until = time.Time{} }, core.ErrNotAvailable},
		{"the film is closed", func(r *fillRig) { r.src.Close() }, nil, core.ErrNotAvailable},
		{"the caller has gone", func(r *fillRig) {
			ctx, stop := context.WithCancel(r.t.Context())
			stop()
			if _, err := r.src.FillPreview(ctx, 11*fillPart, 1); !errors.Is(err, context.Canceled) {
				r.t.Error(err)
			}
		}, func(*fillRig) {}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fillTest(t, func(r *fillRig) {
				time.Sleep(previewGap)
				tc.before(r)
				if tc.want != nil {
					if cost, err := r.fill(11*fillPart, fillPart); !errors.Is(err, tc.want) || cost != (core.PreviewCost{}) {
						r.t.Errorf("%+v, %v", cost, err)
					}
				}
				r.wantAsked()
				if (r.src.PreviewService() == "") != (tc.name == "off") {
					r.t.Errorf("service %q", r.src.PreviewService())
				}
				if tc.after != nil {
					tc.after(r)
					if _, err := r.fill(11*fillPart, fillPart); err != nil {
						r.t.Errorf("afterwards: %v", err)
					}
				}
			})
		})
	}
}

// Downloads don't show among the plays.
func TestPreviewFillWaitsForDownloads(t *testing.T) {
	fillTest(t, func(r *fillRig) {
		t := r.t
		one, two := r.src.CountDownload(), r.src.CountDownload()
		no := func(what string) {
			t.Helper()
			if cost, err := r.fill(11*fillPart, fillPart); !errors.Is(err, core.ErrNotAvailable) || cost.Requests != 0 {
				t.Errorf("%s: %+v, %v", what, cost, err)
			}
		}
		no("two downloads")
		one()
		one()
		no("one download")
		two()
		if _, err := r.fill(11*fillPart, fillPart); err != nil {
			t.Error(err)
		}
		// One that begins between two articles.
		r.f.answer = func(context.Context, string) error { r.src.CountDownload(); return nil }
		if cost, err := r.fill(20*fillPart, 2*fillPart); !errors.Is(err, core.ErrNotAvailable) || cost.Requests != 1 {
			t.Errorf("%+v, %v", cost, err)
		}
		r.wantHeld(20*fillPart, fillPart)
	})
	fillTest(t, func(r *fillRig) { // and one that begins right before the command
		r.f.begins = func() { r.src.CountDownload() }
		if cost, err := r.fill(20*fillPart, fillPart); !errors.Is(err, core.ErrNotAvailable) || cost.Requests != 0 {
			r.t.Errorf("%+v, %v", cost, err)
		}
	})
}

// A play may begin to load the article, or be done with it, before the command goes out.
func TestPreviewFillLooksAgainBeforeTheCommand(t *testing.T) {
	for _, done := range []bool{false, true} {
		fillTest(t, func(r *fillRig) {
			t := r.t
			r.f.begins = func() {
				if done {
					r.watch(20, 1)
					r.watch(22, 15) // more than the memory holds
					return
				}
				r.f.fakeFetcher.mu.Lock()
				r.f.latency = time.Second
				r.f.fakeFetcher.mu.Unlock()
				go func() { _, _ = r.src.ReadAtPrefetchContext(t.Context(), make([]byte, fillPart), 20*fillPart) }()
				synctest.Wait()
			}
			if cost, err := r.fill(20*fillPart, fillPart); core.SourceRetryAt(err).IsZero() || cost != (core.PreviewCost{}) {
				t.Errorf("done %v: %+v, %v", done, cost, err)
			}
			r.f.begins = nil
			if cost, err := r.fill(20*fillPart, fillPart); err != nil || cost != (core.PreviewCost{}) {
				t.Errorf("done %v, the next time: %+v, %v", done, cost, err)
			}
			r.wantHeld(20*fillPart, fillPart)
		})
	}
}

// What is here from another listing of the same post is used, not loaded again.
func TestPreviewFillKnowsOtherListings(t *testing.T) {
	fillTest(t, func(r *fillRig) {
		t := r.t
		if err := r.disk.Pin("other", "playback:live"); err != nil {
			t.Fatal(err)
		}
		film := r.src
		r.src = openSource(t, r.e, "other", append([]byte("<!-- another listing -->\n"), r.doc...)).(*source)
		if r.src.rel == film.rel {
			t.Fatal("it is the same listing")
		}
		r.watch(10, 1)
		if _, err := r.fill(11*fillPart, fillPart); err != nil {
			t.Fatal(err)
		}
		r.wantAsked(11)
		// It is loading another one.
		r.f.fakeFetcher.mu.Lock()
		r.f.latency = time.Minute
		r.f.fakeFetcher.mu.Unlock()
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = r.src.ReadAtPrefetchContext(t.Context(), make([]byte, fillPart), 12*fillPart)
		}()
		synctest.Wait()

		r.src = film
		if cost, err := r.fill(10*fillPart, 4*fillPart); err != nil || cost.Requests != 1 {
			t.Errorf("%+v, %v", cost, err)
		}
		r.wantAsked(11, 13)
		r.wantHeld(10*fillPart, 2*fillPart)
		<-done
		synctest.Wait()
		if cost, err := r.fill(12*fillPart, fillPart); err != nil || cost != (core.PreviewCost{}) {
			t.Errorf("%+v, %v", cost, err)
		}
		r.wantHeld(10*fillPart, 4*fillPart)
	})
}

func TestPreviewFillStopsForTheDay(t *testing.T) {
	fillTest(t, func(r *fillRig) {
		t := r.t
		if r.e.previews.limit != 50<<30 {
			t.Errorf("limit %d", r.e.previews.limit)
		}
		r.e.previews.limit = 2 * fillPart
		midnight := time.Now().UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
		time.Sleep(time.Until(midnight.Add(-time.Hour)))
		if cost, err := r.fill(10*fillPart, 3*fillPart); core.SourceRetryAt(err) != midnight || cost.Requests != 2 {
			t.Errorf("%+v, %v", cost, err)
		}
		if _, err := r.fill(20*fillPart, 1); core.SourceRetryAt(err) != midnight {
			t.Error(err)
		}
		if n := strings.Count(r.log.String(), "level=WARN"); n != 1 {
			t.Errorf("%d warnings: %s", n, &r.log)
		}
		time.Sleep(time.Until(midnight))
		if _, err := r.fill(12*fillPart, 2*fillPart); err != nil {
			t.Error(err)
		}
		if _, err := r.fill(20*fillPart, 1); core.SourceRetryAt(err) != midnight.Add(24*time.Hour) {
			t.Error(err)
		}
		if n := strings.Count(r.log.String(), "level=WARN"); n != 2 {
			t.Errorf("%d warnings after two days", n)
		}
		r.wantAsked(10, 11, 12, 13)
	})
}

func TestPreviewFillOffersToTheCache(t *testing.T) {
	for _, tc := range []struct {
		name   string
		put    func(*fillRig, int) error
		want   error
		offers int
	}{
		{"busy at first", func(_ *fillRig, n int) error {
			if n < 4 {
				return core.ErrPreviewBusy
			}
			return nil
		}, nil, 4},
		{"busy for long", func(*fillRig, int) error { return core.ErrPreviewBusy }, core.ErrPreviewBusy, previewStoreTries},
		{"full", func(*fillRig, int) error { return core.ErrPreviewFull }, core.ErrPreviewFull, 1},
		{"a play was faster", func(r *fillRig, _ int) error {
			if _, err := r.src.ReadAtPrefetchContext(r.t.Context(), make([]byte, fillPart), 11*fillPart); err != nil {
				r.t.Error(err)
			}
			for !r.disk.HasIndexedSegment("film", 11) {
				time.Sleep(time.Millisecond)
			}
			return nil
		}, nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fillTest(t, func(r *fillRig) {
				r.disk.put = func(n int) error { return tc.put(r, n) }
				if _, err := r.fill(11*fillPart, fillPart); !errors.Is(err, tc.want) {
					r.t.Error(err)
				}
				r.wantAsked(11)
				if len(r.disk.offers) != tc.offers || len(slices.Compact(r.disk.offers)) != 1 {
					r.t.Errorf("%d offers, want %d of the same bytes", len(r.disk.offers), tc.offers)
				}
				if tc.want == nil {
					r.wantHeld(11*fillPart, fillPart)
				}
			})
		})
	}
}

// An article that the disk does not give is tried again, but not for ever: the other
// marks of the title wait for this one.
func TestPreviewFillGivesUpAnUnreadableRecord(t *testing.T) {
	fillTest(t, func(r *fillRig) {
		t := r.t
		if err := r.disk.Put("film", 11, encodeSegment(&segData{begin: 11 * fillPart, data: r.data[11*fillPart:][:fillPart], fileSize: fillSize, total: fillParts,
			name: "film.mkv", rangeExact: true})); err != nil {
			t.Fatal(err)
		}
		for _, tries := range []int{previewReadTries - 1, previewReadTries} {
			r.src.Close()
			r.src = openSource(t, r.e, "film", r.doc).(*source) // another play
			r.disk.unread = core.ErrPreviewBusy
			for range tries {
				if _, err := r.fill(11*fillPart, 1000); !errors.Is(err, core.ErrPreviewBusy) {
					t.Errorf("%v", err)
				}
			}
			r.disk.unread = nil
			if tries < previewReadTries {
				continue
			}
			if _, err := r.fill(11*fillPart, 1000); !errors.Is(err, errors.ErrUnsupported) {
				t.Errorf("after %d tries: %v", tries, err)
			}
			if _, err := r.fill(12*fillPart, 1000); err != nil {
				t.Errorf("the next one: %v", err)
			}
		}
		r.src.Close()
		r.src = openSource(t, r.e, "film", r.doc).(*source)
		if _, err := r.fill(11*fillPart, 1000); err != nil {
			t.Errorf("the next play: %v", err)
		}
		r.wantHeld(11*fillPart, 1000)
		r.wantAsked(12)
	})
}

// segment is a record of part 11 as the disk has it.
func (r *fillRig) segment(length int64, article string) *segData {
	seg := &segData{begin: 11 * fillPart, data: r.data[11*fillPart:][:length], fileSize: fillSize, total: fillParts, name: "film.mkv", rangeExact: true}
	seg.tag(article)
	return seg
}

// repostOf11 lists a repost of part 11 that is 128 bytes shorter.
func (r *fillRig) repostOf11() {
	r.t.Helper()
	r.doc = withRepost(r.t, r.f.fakeFetcher, r.doc, "film.mkv", 12, samePart)
	r.src.Close()
	r.src = openSource(r.t, r.e, "film", r.doc).(*source)
}

// A play stores a repost with another range while the preview's article comes. The index
// goes by the play and by what is on the disk, not by the article that came too late.
func TestPreviewFillLearnsWhatWon(t *testing.T) {
	const short = fillPart - 128
	for _, tc := range []struct {
		name          string
		stores, knows bool
	}{
		{"the play has stored and learned", true, true},
		{"its record is all there is", true, false},
		{"the play has learned and not stored yet", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fillTest(t, func(r *fillRig) {
				t := r.t
				r.repostOf11()
				pf := r.src.plan.vols[0]
				r.disk.put = func(int) error {
					seg := r.segment(short, altID("film.mkv", 12))
					if tc.stores {
						if err := r.disk.Put("film", 11, encodeSegment(seg)); err != nil {
							t.Error(err)
						}
					}
					if tc.knows {
						r.e.learnSegment(r.src.rel, pf, 11, seg)
					}
					return nil
				}
				if _, err := r.fill(11*fillPart, 1000); err != nil {
					t.Error(err)
				}
				if begin, end, exact := pf.rangeOf(11); begin != 11*fillPart || end != 11*fillPart+short || !exact {
					t.Errorf("the index has %d to %d, %v", begin, end, exact)
				}
				if tc.stores {
					r.wantHeld(11*fillPart, short)
				}
			})
		})
	}
}

// A record that names another article than the slot's is none for a picture, however well
// its place and checksum fit.
func TestPicturesReadTheSlotsOwnArticle(t *testing.T) {
	for _, tc := range []struct {
		name, article string
		good          bool
	}{
		{"the listed one", postID("film.mkv", 12), true},
		{"a repost", altID("film.mkv", 12), true},
		{"no name, from an earlier version", "", true},
		{"another part", postID("film.mkv", 13), false},
		{"another file", postID("other.mkv", 12), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fillTest(t, func(r *fillRig) {
				t := r.t
				r.repostOf11()
				seg := r.segment(fillPart, tc.article)
				if err := r.disk.Put("film", 11, encodeSegment(seg)); err != nil {
					t.Fatal(err)
				}
				if _, err := r.fill(11*fillPart, 1000); errors.Is(err, errors.ErrUnsupported) == tc.good || tc.good && err != nil {
					t.Errorf("a fill: %v", err)
				}
				r.wantAsked()
				r.e.learnSegment(r.src.rel, r.src.plan.vols[0], 11, seg)
				n, err := r.src.ReadHeldAtContext(t.Context(), make([]byte, 1000), 11*fillPart)
				if good := n == 1000 && err == nil; good != tc.good {
					t.Errorf("a held read: %d bytes, %v", n, err)
				}
			})
		})
	}
}

// Pieces from before a restart are used, not loaded again. Where they are in the film
// stands in them.
func TestPreviewFillAfterARestart(t *testing.T) {
	fillTest(t, func(r *fillRig) {
		t := r.t
		r.watch(20, 1)
		if _, err := r.fill(10*fillPart, 3*fillPart); err != nil {
			t.Fatal(err)
		}
		dir := r.disk.Directory()
		r.src.Close()
		r.e.Close()
		r.disk.Close()
		r.f.asked = nil

		// The third piece did not survive.
		var damaged string
		if err := filepath.WalkDir(dir, func(path string, _ os.DirEntry, err error) error {
			if b, _ := os.ReadFile(path); bytes.HasSuffix(b, r.data[12*fillPart:13*fillPart]) {
				damaged = path
			}
			return err
		}); err != nil || damaged == "" {
			t.Fatal("piece not found", err)
		}
		b, _ := os.ReadFile(damaged)
		b[len(b)-1]++
		if err := os.WriteFile(damaged, b, 0o600); err != nil {
			t.Fatal(err)
		}

		r.open(dir)
		if n := r.src.HeldFrom(10*fillPart, 1); n != 0 {
			t.Fatalf("%d bytes held: the case is not tested", n)
		}
		calls := r.f.totalCalls()
		if cost, err := r.fill(10*fillPart, 2*fillPart); err != nil || cost != (core.PreviewCost{}) {
			t.Errorf("%+v, %v", cost, err)
		}
		r.wantHeld(10*fillPart, 2*fillPart)
		if _, err := r.fill(20*fillPart, fillPart); err != nil {
			t.Error(err)
		}
		r.wantHeld(20*fillPart, fillPart)
		if _, err := r.fill(12*fillPart, 1); !errors.Is(err, errors.ErrUnsupported) {
			t.Errorf("a damaged piece: %v", err)
		}
		r.wantAsked()
		if n := r.f.totalCalls() - calls; n != 0 {
			t.Errorf("%d articles were loaded", n)
		}
	})
}

// A play goes its own way while a picture's article hangs, also for the same article,
// and closing the film waits for nothing.
func TestPreviewFillHoldsUpNobody(t *testing.T) {
	fillTest(t, func(r *fillRig) {
		t := r.t
		refs := func() int {
			synctest.Wait() // a write or the opening may still have one
			r.e.mu.Lock()
			defer r.e.mu.Unlock()
			return r.src.rel.refs
		}
		before := refs()
		let := make(chan struct{})
		r.f.answer = func(context.Context, string) error { <-let; return context.Canceled }
		done := make(chan error, 1)
		go func() {
			_, err := r.fill(11*fillPart, fillPart)
			done <- err
		}()
		time.Sleep(previewGap)
		synctest.Wait()
		r.wantAsked(11)
		started := time.Now()
		buf := make([]byte, 2*fillPart)
		if n, err := r.src.ReadAtContext(core.WithPlaybackRead(t.Context(), core.PlaybackRead{PlayID: "play"}), buf, 11*fillPart); n != len(buf) || err != nil {
			t.Errorf("the play got %d bytes, %v", n, err)
		}
		if _, err := r.src.FillPreview(t.Context(), 30*fillPart, 1); !errors.Is(err, core.ErrNotAvailable) {
			t.Errorf("a second one beside it: %v", err)
		}
		r.src.Close()
		if took := time.Since(started); took != 0 {
			t.Errorf("it took %v", took)
		}
		close(let)
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
		if n := refs(); n != before-1 {
			t.Errorf("%d references to the release, %d before the film was closed", n, before)
		}
	})
}

func TestPreviewReserve(t *testing.T) {
	fillTest(t, func(r *fillRig) {
		r.watch(4, 3)
		for _, c := range []struct {
			from, end int64
			want      bool
		}{
			{4 * fillPart, 7 * fillPart, true},
			{4*fillPart + 9, 5 * fillPart, true},
			{4 * fillPart, 7*fillPart + 1, false},
			{4*fillPart - 1, 5 * fillPart, false},
			{4 * fillPart, 4 * fillPart, false},
			{5 * fillPart, 4 * fillPart, false},
			{-1, 5 * fillPart, false},
			{fillSize, fillSize + 1, false},
		} {
			if got := r.src.PreviewReserve(c.from, c.end); got != c.want {
				r.t.Errorf("[%d, %d): %v", c.from, c.end, got)
			}
		}
	})
}

// newArchiveRig opens a film in posted volumes. The opening reads the headers of the
// first two volumes and of the last one.
func newArchiveRig(t *testing.T, film []byte, partSize int, vols [][]byte, name func(int) string) *fillRig {
	t.Helper()
	return newEncryptedRig(t, film, partSize, vols, name, "")
}

func newEncryptedRig(t *testing.T, film []byte, partSize int, vols [][]byte, name func(int) string, password string) *fillRig {
	t.Helper()
	r := &fillRig{t: t, f: &fillFetcher{fakeFetcher: newFakeFetcher()}, data: film}
	r.doc = postVolumes(t, r.f.fakeFetcher, partSize, vols, name)
	if password != "" {
		r.doc = passwordNZB(r.doc, password)
	}
	r.open(t.TempDir())
	r.play(0, 1)
	return r
}

func (r *fillRig) play(off, n int64) {
	r.t.Helper()
	buf := make([]byte, n)
	if got, err := r.src.ReadAtPrefetchContext(r.t.Context(), buf, off); int64(got) != n || err != nil || !bytes.Equal(buf, r.data[off:off+n]) {
		r.t.Fatalf("a play from %d on: %d bytes, %v", off, got, err)
	}
	synctest.Wait()
}

// wantIDs compares what previews asked for, given as volume and part from 1 on.
func (r *fillRig) wantIDs(name func(int) string, want ...[2]int) {
	r.t.Helper()
	var ids []string
	for _, w := range want {
		ids = append(ids, postID(name(w[0]-1), w[1]))
	}
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	if !slices.Equal(r.f.asked, ids) {
		r.t.Errorf("asked for %v, want %v", r.f.asked, ids)
	}
	r.f.asked = nil
}

const (
	volumeSize = 400_000
	volumePart = 70_001 // six articles
)

func filmInRAR5(t *testing.T) *fillRig {
	film := mkvBytes(21, 3_000_000)
	vols := buildRAR(t, []archivetest.RARFile{{Name: "Film/Film.mkv", Data: film}}, archivetest.RAROptions{Version: 5, VolumeSize: volumeSize, NewNumbering: true})
	return newArchiveRig(t, film, volumePart, vols, newStyle("Film"))
}

// Far ahead in an archive nobody has read the header of the volume yet. It costs one
// more article, and that only once.
func TestPreviewFillInArchives(t *testing.T) {
	film := mkvBytes(21, 3_000_000)
	rar := func(version int) [][]byte {
		return buildRAR(t, []archivetest.RARFile{{Name: "Film/Film.mkv", Data: film}}, archivetest.RAROptions{Version: version, VolumeSize: volumeSize, NewNumbering: true})
	}
	split := func(i int) string { return fmt.Sprintf("Film.7z.%03d", i+1) }
	small := mkvBytes(22, 150*1500)
	for _, tc := range []struct {
		name  string
		film  []byte
		vols  [][]byte
		part  int
		style func(int) string
		off   int64
		first [][2]int // asked for by the first mark
	}{
		{"RAR 5", film, rar(5), volumePart, newStyle("Film"), 1_700_000, [][2]int{{5, 1}, {5, 2}, {5, 3}}},
		{"RAR 4", film, rar(4), volumePart, newStyle("Film"), 1_700_000, [][2]int{{5, 1}, {5, 2}, {5, 3}}},
		{"RAR 4, old names", film, rar(4), volumePart, oldStyle("Film"), 1_700_000, [][2]int{{5, 1}, {5, 2}, {5, 3}}},
		{"7z", film, cut(archivetest.Build7zCopy([]archivetest.SevenZipFile{{Name: "Film.mkv", Data: film}}, false), volumeSize), volumePart, split, 1_700_000, [][2]int{{5, 1}, {5, 2}, {5, 3}}},
		{"RAR 5 with longer headers from volume 129 on", small, buildRAR(t, []archivetest.RARFile{{Name: "Film.mkv", Data: small}}, archivetest.RAROptions{Version: 5, VolumeSize: 1600}), 700, newStyle("Film"), 200_000, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newArchiveRig(t, tc.film, tc.part, tc.vols, tc.style)
				calls := r.f.totalCalls()
				n := int64(tc.part)
				if _, err := r.fill(tc.off, n); err != nil {
					t.Fatal(err)
				}
				r.wantHeld(tc.off, n)
				if r.f.totalCalls() != calls {
					t.Error("articles went through ordinary reads")
				}
				if tc.first == nil {
					return
				}
				r.wantIDs(tc.style, tc.first...)
				if r.disk.HasIndexedSegment("film", r.src.plan.vols[4].cacheSlot(0)) {
					t.Error("the header's article takes room in the previews' share")
				}
				// The same volume again, and one mark across two volumes.
				if _, err := r.fill(tc.off+2*n, 10); err != nil {
					t.Error(err)
				}
				r.wantIDs(tc.style, [2]int{5, 4})
				edge := r.src.plan.layout().ext[2].inner
				if _, err := r.fill(edge-10, 20); err != nil {
					t.Error(err)
				}
				// The first article of volume 3 has bytes of the film too. Opening a 7z
				// reads no header of the second volume.
				if tc.name == "7z" {
					r.wantIDs(tc.style, [2]int{2, 1}, [2]int{3, 1}, [2]int{2, 6})
				} else {
					r.wantIDs(tc.style, [2]int{3, 1}, [2]int{2, 6})
				}
				r.wantHeld(edge-10, 20)
				r.play(0, int64(len(tc.film)))
			})
		})
	}
}

// playState is all that a play goes by in an archive.
type playState struct {
	lay       *layout
	info      []volInfo
	verified  []bool
	head      int
	tail      int
	gap       bool
	rebuilds  bool
	inspected int
	pending   int
	err       error
	uniform   bool
	sizes     []int64
	names     []string
	slots     []int
	chains    [][3]any
	pieces    []piece
	reserve   []bool
}

func (r *fillRig) playState() playState {
	p := r.src.plan
	st := playState{pieces: p.heldPieces(0, p.size)}
	for k, pf := range p.vols {
		from, to, gap := p.unconfirmed(k)
		st.chains = append(st.chains, [3]any{from, to, gap})
		st.sizes, st.names, st.slots = append(st.sizes, pf.Size()), append(st.names, pf.Name()), append(st.slots, pf.numSlots())
	}
	for off := int64(0); off < p.size; off += 1000 {
		st.reserve = append(st.reserve, r.src.PreviewReserve(off, min(off+1000, p.size)))
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	st.lay, st.info, st.verified, st.head, st.tail = p.lay, slices.Clone(p.info), slices.Clone(p.verified), p.rarHead, p.rarTail
	st.gap, st.rebuilds, st.inspected, st.pending, st.err, st.uniform = p.rarGap, p.exact != nil, len(p.exactInspected), len(p.pending), p.exactErr, p.uniformRAR
	return st
}

// indexed is what the index of a play knows of a volume's articles.
func (r *fillRig) indexed(vol int) (size bool, slots []int) {
	pf := r.src.plan.vols[vol]
	for i := range pf.numSlots() {
		if pf.slotKnown(i) {
			slots = append(slots, i)
		}
	}
	return pf.SizeKnown(), slots
}

// What previews find out about an archive changes nothing for a play, whether it fits or
// not: neither what it would read nor what counts as its reserve.
func TestPreviewFillLeavesAPlaysStateAlone(t *testing.T) {
	film := mkvBytes(23, 63_000)
	even := []int{10_000, 10_000, 10_000, 10_000, 10_000, 10_000, 3_000}
	odd := []int{10_000, 10_000, 5_000, 15_000, 10_000, 10_000, 3_000}
	split := func(i int) string { return fmt.Sprintf("film.7z.%03d", i+1) }
	seven := cut(archivetest.Build7zCopy([]archivetest.SevenZipFile{{Name: "film.mkv", Data: film}}, false), 10_000)
	for _, tc := range []struct {
		name   string
		vols   [][]byte
		style  func(int) string
		change func(*core.ArticlePart)
		fits   int // of the volumes 3 to 6
	}{
		{"RAR", buildIrregularRAR5("film.mkv", film, even), newStyle("film"), nil, 4},
		{"RAR with other volumes", buildIrregularRAR5("film.mkv", film, odd), newStyle("film"), nil, 2},
		{"7z", seven, split, nil, 4},
		{"7z with other volumes", seven, split, func(p *core.ArticlePart) { p.FileSize++ }, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newArchiveRig(t, film, 3000, tc.vols, tc.style)
				r.f.change = tc.change
				before, fits := r.playState(), 0
				if tc.change != nil {
					r.f.change = func(p *core.ArticlePart) {
						if p.Part == 1 {
							tc.change(p)
						}
					}
				}
				for _, vol := range []int{5, 2, 4, 3} { // also from the end on, where a play's chain could grow
					at := before.lay.ext[vol].inner + 4000
					_, err := r.fill(at, 100)
					if err == nil {
						fits++
						r.wantHeld(at, 100)
						if r.src.PreviewReserve(at, at+100) {
							t.Errorf("a play's reserve in volume %d", vol+1)
						}
					} else if !errors.Is(err, errors.ErrUnsupported) {
						t.Error(err)
					}
				}
				if fits != tc.fits {
					t.Errorf("%d volumes fit, want %d", fits, tc.fits)
				}
				if after := r.playState(); !reflect.DeepEqual(after, before) {
					t.Errorf("a play finds\n%+v\nnot\n%+v", after, before)
				}
			})
		})
	}
}

// A volume that is no good is read once. Only a play's own look or another layout makes
// it worth a new one.
func TestPreviewFillRemembersAVolume(t *testing.T) {
	t.Run("until a play has read it", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r, name := filmInRAR5(t), newStyle("Film")
			r.f.answer = func(context.Context, string) error { return core.ErrArticleMissing }
			for range 3 {
				if _, err := r.fill(1_700_000, 1000); !errors.Is(err, errors.ErrUnsupported) {
					t.Error(err)
				}
			}
			r.wantIDs(name, [2]int{5, 1})
			r.f.answer = nil
			r.play(1_700_000, 1000)
			if _, err := r.fill(1_800_000, 1000); err != nil {
				t.Error(err)
			}
			r.wantIDs(name, [2]int{5, 3})
		})
	})
	t.Run("not when it was only for now", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r, name := filmInRAR5(t), newStyle("Film")
			r.f.answer = func(context.Context, string) error { return core.ErrPreviewBusy }
			if _, err := r.fill(1_700_000, 1000); !errors.Is(err, core.ErrPreviewBusy) {
				t.Error(err)
			}
			r.f.answer = nil
			if _, err := r.fill(1_700_000, 1000); err != nil {
				t.Error(err)
			}
			r.wantIDs(name, [2]int{5, 1}, [2]int{5, 1}, [2]int{5, 2})
		})
	})
	t.Run("not for another layout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			film, name := mkvBytes(23, 63_000), newStyle("film")
			r := newArchiveRig(t, film, 3000, buildIrregularRAR5("film.mkv", film, []int{10_000, 10_000, 5_000, 15_000, 10_000, 10_000, 3_000}), name)
			if _, err := r.fill(21_000, 100); !errors.Is(err, errors.ErrUnsupported) {
				t.Error(err)
			}
			r.play(21_000, 100) // finds the same and reads all headers
			if _, err := r.fill(30_000, 100); err != nil {
				t.Error(err)
			}
			r.wantHeld(30_000, 100)
			r.wantIDs(name, [2]int{3, 1}, [2]int{4, 2})
		})
	})
}

// The index of the plays learns only from articles that are on the disk. What the header
// says stays with previews, whose later articles prove their place by it.
func TestPreviewFillTeachesPlaysOnlyWhatIsHere(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, name := filmInRAR5(t), newStyle("Film")
		at := r.src.plan.layout().ext[4].inner
		lost := postID(name(4), 4)
		r.f.answer = func(_ context.Context, id string) error {
			if id == lost {
				return core.ErrArticleMissing
			}
			return nil
		}
		if _, err := r.fill(at+3*volumePart, 1000); !errors.Is(err, errors.ErrUnsupported) {
			t.Error(err)
		}
		r.wantIDs(name, [2]int{5, 1}, [2]int{5, 4})
		if size, slots := r.indexed(4); size || len(slots) != 0 {
			t.Errorf("size %v, articles %v known without one here", size, slots)
		}
		if _, err := r.fill(at+2*volumePart, 1000); err != nil {
			t.Error(err)
		}
		r.wantIDs(name, [2]int{5, 3})
		r.wantHeld(at+2*volumePart, 1000)
		if size, slots := r.indexed(4); !size || !slices.Equal(slots, []int{2}) {
			t.Errorf("size %v, articles %v known, want the one that is here", size, slots)
		}
		if _, err := r.fill(at, 1000); err != nil {
			t.Error(err)
		}
		r.wantIDs(name, [2]int{5, 1}) // now its bytes are wanted
		r.wantHeld(at, 1000)
	})
}

// A header that only a preview has read rules out no repost of its article, whose range
// can be another one.
func TestPreviewFillRulesOutNoRepost(t *testing.T) {
	for _, previews := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			film, name := mkvBytes(21, 3_000_000), newStyle("Film")
			vols := buildRAR(t, []archivetest.RARFile{{Name: "Film/Film.mkv", Data: film}}, archivetest.RAROptions{Version: 5, VolumeSize: volumeSize, NewNumbering: true})
			r, s := fromNews(t, film, volumePart, vols, name, func(f *fakeFetcher, doc []byte) []byte {
				doc = withRepost(t, f, doc, name(4), 1, samePart)
				a := f.articles[altID(name(4), 1)]
				a.data, a.part.End = vols[4][:volumePart+1], volumePart+1 // split one byte later
				f.articles[altID(name(4), 1)] = a
				return doc
			})
			at := r.src.plan.layout().ext[4].inner + 4*volumePart
			if previews {
				s.SetMissing(true, postID(name(4), 5)) // nothing of the volume gets stored
				if _, err := r.src.FillPreview(t.Context(), at, 1000); !errors.Is(err, errors.ErrUnsupported) {
					t.Error(err)
				}
				s.SetMissing(false, postID(name(4), 5))
				if s.BodyRequests(postID(name(4), 1)) != 1 {
					t.Error("the preview has not read the header")
				}
			}
			s.SetMissing(true, postID(name(4), 1))
			r.play(at, 100_000)
		})
	}
}

// Previews know no password: a set that needs one for its headers gets nothing, and the
// keys of the plays are left alone.
func TestPreviewFillMakesNoKeys(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, name := filmInRAR5(t), newStyle("Film")
		r.doc = passwordNZB(r.doc, "p\u0101ss\U0001F510word")
		r.src.Close()
		r.e.Close()
		r.open(t.TempDir())
		r.play(0, 1)
		r.e.log = slog.New(slog.NewTextHandler(&r.log, &slog.HandlerOptions{Level: slog.LevelDebug}))
		a := r.f.articles[postID(name(4), 1)]
		a.data = bytes.Clone(a.data)
		copy(a.data, readFixture(t, "rar-encrypted/rar5-headerstrue-multitrue.part2.rar"))
		r.f.articles[postID(name(4), 1)] = a
		if _, err := r.fill(1_700_000, 1000); !errors.Is(err, errors.ErrUnsupported) {
			t.Error(err)
		}
		r.wantIDs(name, [2]int{5, 1})
		if !strings.Contains(r.log.String(), archive.ErrPasswordRequired.Error()) {
			t.Errorf("it ended for another reason: %s", &r.log)
		}
		if n := reflect.ValueOf(&r.src.rel.rarPasswords).Elem().FieldByName("derivations").Uint(); n != 0 {
			t.Errorf("%d keys were made", n)
		}
	})
}

// What a preview read counts for the layout it began with, and for no other.
func TestPreviewVolumesBelongToALayout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := filmInRAR5(t).src.plan
		look := func() *previewVolume {
			_, unread, _ := p.previewPieces(1_700_000, 1_700_100)
			return unread
		}
		v, first, bad := *look(), p.lay, p.info[4]
		bad.dataOff++
		again := *first
		p.lay = &again
		if p.rememberPreview(v, p.info[4], new(volumeStart)) || look() == nil {
			t.Error("a header compared with the layout before")
		}
		p.lay, p.exactErr = first, ErrCorrupt
		if p.rememberPreview(v, p.info[4], new(volumeStart)) {
			t.Error("a header of an archive that is no good")
		}
		if pieces, unread, err := p.previewPieces(0, 100); len(pieces) != 0 || unread != nil || !errors.Is(err, errors.ErrUnsupported) {
			t.Errorf("places in an archive that is no good: %v, %v, %v", pieces, unread, err)
		}
		p.exactErr = nil
		if look() == nil {
			t.Error("one of the two was kept")
		}
		for _, fits := range []bool{true, false} {
			info := p.info[4]
			if !fits {
				info = bad
			}
			if p.rememberPreview(v, info, new(volumeStart)) != fits || look() != nil {
				t.Errorf("fits: not %v, or not kept", fits)
			}
			p.lay = &again
			if look() == nil {
				t.Error("kept for another layout")
			}
			p.lay = first
		}

		// While a play reads all headers, only what is proven for plays has a place. Its
		// own look at one volume is as good as a preview's otherwise.
		for _, own := range []bool{false, true} {
			p.previews, p.verified[4] = previewVolumes{}, own
			if !own {
				p.rememberPreview(v, p.info[4], new(volumeStart))
			}
			if pieces, unread, err := p.previewPieces(1_700_000, 1_700_100); len(pieces) != 1 || unread != nil || err != nil {
				t.Errorf("own look %v: %v, %v, %v", own, pieces, unread, err)
			}
			p.exact = make(chan struct{})
			if pieces, unread, err := p.previewPieces(1_700_000, 1_700_100); len(pieces) != 0 || unread != nil || core.SourceRetryAt(err).IsZero() {
				t.Errorf("own look %v, meanwhile: %v, %v, %v", own, pieces, unread, err)
			}
			if pieces, _, err := p.previewPieces(0, 100); len(pieces) != 1 || err != nil {
				t.Errorf("a proven place meanwhile: %v, %v", pieces, err)
			}
			p.exact = nil
		}
	})
}

// While a play reads all headers, a preview comes back later.
func TestPreviewFillWaitsForAPlaysHeaders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		film, name := mkvBytes(23, 63_000), newStyle("film")
		r := newArchiveRig(t, film, 3000, buildIrregularRAR5("film.mkv", film, []int{10_000, 10_000, 14_000, 14_000, 12_000, 3_000}), name)
		if _, err := r.fill(44_000, 100); !errors.Is(err, errors.ErrUnsupported) {
			t.Error(err)
		}
		r.f.fakeFetcher.mu.Lock()
		r.f.latency = 10 * time.Second
		r.f.fakeFetcher.mu.Unlock()
		done := make(chan error, 1)
		go func() {
			_, err := r.src.ReadAtContext(t.Context(), make([]byte, 100), 44_000)
			done <- err
		}()
		synctest.Wait()
		if _, err := r.fill(44_000, 100); core.SourceRetryAt(err).IsZero() {
			t.Error(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if _, err := r.fill(55_000, 100); err != nil {
			t.Error(err)
		}
		r.wantHeld(55_000, 100)
		r.wantIDs(name, [2]int{5, 3})
	})
}

// fromNews opens the posted volumes with the real fetcher.
func fromNews(t *testing.T, film []byte, partSize int, vols [][]byte, name func(int) string, change func(*fakeFetcher, []byte) []byte) (*fillRig, *nntptest.Server) {
	t.Helper()
	s := nntptest.Start(t, nntptest.Options{Pipe: true, Latency: 20 * time.Millisecond})
	r := &fillRig{t: t, f: &fillFetcher{fakeFetcher: newFakeFetcher()}, data: film}
	r.doc = postVolumes(t, r.f.fakeFetcher, partSize, vols, name)
	if change != nil {
		r.doc = change(r.f.fakeFetcher, r.doc)
	}
	for id, a := range r.f.articles {
		if _, err := s.AddYenc(id, a.data, yenc.EncodeOptions{Name: a.part.Name, FileSize: a.part.FileSize, Part: a.part.Part, Total: a.part.Total, Begin: a.part.Begin}); err != nil {
			t.Fatal(err)
		}
	}
	news := usenet.New([]config.UsenetProvider{s.Provider("p", 8)}, usenet.Options{DialContext: s.Dial, Logger: slog.New(slog.DiscardHandler)})
	t.Cleanup(func() { news.Close() })
	r.e = newTestEngine(t, news, openDisk(t, t.TempDir()), Options{HotBufferBytes: 1 << 20, ReadAheadMin: 1, ReadAheadMax: 1, FillPreviews: true})
	r.src = openSource(t, r.e, "film", r.doc).(*source)
	r.play(0, 1)
	return r, s
}

// A preview reads a header while a play finds out that the archive does not add up. What
// the preview brings back must not make the old places good.
func TestPreviewFillDuringAPlaysBadArchive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		film, name := mkvBytes(23, 63_000), newStyle("film")
		extra := archivetest.RAR5Block(9, 4, nil, nil, false, 0) // a block that readers skip
		more := len(extra)
		vols := buildIrregularRAR5("film.mkv", film, []int{10_000, 10_000, 10_000, 10_000, 10_000, 10_000, 3_000})
		other := buildIrregularRAR5("film.mkv", film, []int{10_000, 10_000, 10_000 - more, 10_000 + more, 10_000, 10_000, 3_000})
		vols[2] = slices.Insert(other[2], len(archivetest.RAR5Signature)+len(archivetest.RAR5MainHeader(true, 2, false)), extra...)
		r, s := fromNews(t, film, 3000, vols, name, nil)
		var first atomic.Bool
		s.SetFault(func(cmd, arg string) (f nntptest.Fault) {
			if cmd == "BODY" && arg == postID(name(2), 1) && first.CompareAndSwap(false, true) {
				f.Delay = 400 * time.Millisecond
			}
			return f
		})
		done := make(chan error, 1)
		go func() {
			_, err := r.src.FillPreview(t.Context(), 21_000, 100)
			done <- err
		}()
		time.Sleep(100 * time.Millisecond)
		if !first.Load() {
			t.Fatal("the preview asks for nothing")
		}
		buf := make([]byte, 100)
		if n, err := r.src.ReadAtContext(t.Context(), buf, 21_000); err == nil {
			t.Fatalf("%d bytes from an archive that does not add up", n)
		}
		select {
		case err := <-done:
			t.Fatalf("the preview was faster: %v", err)
		default:
		}
		if err := <-done; !errors.Is(err, errors.ErrUnsupported) {
			t.Errorf("the preview: %v", err)
		}
		for _, off := range []int64{21_000, 31_000, 51_000} {
			if n, err := r.src.ReadAtContext(t.Context(), buf, off); err == nil {
				t.Errorf("%d bytes at %d, right: %v", n, off, bytes.Equal(buf, film[off:off+100]))
			}
			if n := r.src.HeldFrom(off, 100); n != 0 {
				t.Errorf("%d bytes for previews at %d", n, off)
			}
		}
	})
}

// A jump reads the headers from the nearer end. A preview near the other end must not
// turn it round, to a volume that is not to be had.
func TestPreviewFillLeavesAJumpItsWay(t *testing.T) {
	for _, previews := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			film, name := mkvBytes(21, 3_000_000), newStyle("Film")
			vols := buildRAR(t, []archivetest.RARFile{{Name: "Film/Film.mkv", Data: film}}, archivetest.RAROptions{Version: 5, VolumeSize: volumeSize, NewNumbering: true})
			if len(vols) != 8 {
				t.Fatalf("%d volumes", len(vols))
			}
			r, s := fromNews(t, film, volumePart, vols, name, nil)
			lay := r.src.plan.layout()
			if previews {
				if _, err := r.src.FillPreview(t.Context(), lay.ext[6].inner+100_000, 1000); err != nil {
					t.Fatal(err)
				}
			}
			s.SetMissing(true, postID(name(5), 1))
			r.play(lay.ext[4].inner+100_000, 1000)
			for k, want := range []int{2: 1, 1, 1, 0} {
				if k >= 2 && s.BodyRequests(postID(name(k), 1)) != want {
					t.Errorf("previews %v: the header of volume %d was read %d times", previews, k+1, s.BodyRequests(postID(name(k), 1)))
				}
			}
		})
	}
}

// What a header says goes before what was calculated. A preview ends there, and a play
// finds everything as without one.
func TestPreviewFillWithVolumesOfOtherSizes(t *testing.T) {
	film := mkvBytes(23, 63_000)
	extra := archivetest.RAR5Block(9, 4, nil, nil, false, 0) // a block that readers skip
	more := len(extra)
	for _, tc := range []struct {
		name  string
		packs []int
		off   int64
		asked [][2]int
		reads bool
	}{
		{"the volume is shorter", []int{10_000, 10_000, 5_000, 15_000, 10_000, 10_000, 3_000}, 21_000, [][2]int{{3, 1}}, false},
		{"the volume is longer", []int{10_000, 10_000, 5_000, 15_000, 10_000, 10_000, 3_000}, 31_000, [][2]int{{4, 1}}, false},
		{"others before it are, and it evens out", []int{10_000, 10_000, 5_000, 15_000, 10_000, 10_000, 3_000}, 44_000, [][2]int{{5, 1}, {5, 2}}, true},
		{"as long, but its header is longer", []int{10_000, 10_000, 10_000 - more, 10_000 + more, 10_000, 10_000, 3_000}, 21_000, [][2]int{{3, 1}}, false},
		{"the sum is another one", []int{10_000, 10_000, 14_000, 14_000, 12_000, 3_000}, 44_000, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				vols := buildIrregularRAR5("film.mkv", film, tc.packs)
				if tc.packs[2] == 10_000-more {
					vols[2] = slices.Insert(vols[2], len(archivetest.RAR5Signature)+len(archivetest.RAR5MainHeader(true, 2, false)), extra...)
				}
				r := newArchiveRig(t, film, 3000, vols, newStyle("film"))
				p := r.src.plan
				lay := p.layout()
				if _, err := r.fill(tc.off, 100); (err == nil) != tc.reads || err != nil && !errors.Is(err, errors.ErrUnsupported) {
					t.Errorf("%v", err)
				}
				r.wantIDs(newStyle("film"), tc.asked...)
				if !tc.reads && len(r.disk.offers) != 0 {
					t.Error("something was stored")
				}
				if p.layout() != lay || p.exactErr != nil || len(p.exactInspected) != 0 {
					t.Error("the preview changed the layout")
				}
				if !tc.reads && tc.asked != nil && p.verified[tc.asked[0][0]-1] {
					t.Error("the volume counts as checked")
				}
				buf := make([]byte, len(film))
				if n, err := r.src.ReadAtContext(t.Context(), buf, 0); n != len(buf) || err != nil && err != io.EOF || !bytes.Equal(buf, film) {
					t.Errorf("a play: %d bytes, %v", n, err)
				}
			})
		})
	}
}

// Nothing is taken from a volume whose first article is no good.
func TestPreviewFillNeedsAGoodHeader(t *testing.T) {
	change := func(change func(*core.ArticlePart)) func(*fillRig) {
		return func(r *fillRig) { r.f.change = change }
	}
	id := postID(newStyle("Film")(4), 1)
	for _, tc := range []struct {
		name   string
		before func(*fillRig)
	}{
		{"missing", func(r *fillRig) {
			r.f.answer = func(context.Context, string) error { return core.ErrArticleMissing }
		}},
		{"of another part", change(func(p *core.ArticlePart) { p.Part = 2 })},
		{"of a longer file", change(func(p *core.ArticlePart) { p.FileSize++ })},
		{"of a post with more parts", change(func(p *core.ArticlePart) { p.Total++ })},
		{"with another name", change(func(p *core.ArticlePart) { p.Name = "other.rar" })},
		{"without a checksum", change(func(p *core.ArticlePart) { p.CRCChecked = false })},
		{"from further on", change(func(p *core.ArticlePart) { p.Begin++; p.End++ })},
		{"a damaged header", func(r *fillRig) { r.f.articles[id].data[30] ^= 1 }},
		{"another volume", func(r *fillRig) {
			a := r.f.articles[id]
			a.data = r.f.articles[postID(newStyle("Film")(3), 1)].data
			r.f.articles[id] = a
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := filmInRAR5(t)
				tc.before(r)
				if _, err := r.fill(1_700_000, 1000); !errors.Is(err, errors.ErrUnsupported) {
					t.Errorf("%v", err)
				}
				r.wantIDs(newStyle("Film"), [2]int{5, 1})
				if r.src.plan.vols[4].SizeKnown() || len(r.disk.offers) != 0 || r.src.plan.verified[4] || r.src.plan.exactErr != nil {
					t.Error("it left something behind")
				}
			})
		})
	}
}

// The header's article is read once: not at all if it is here, and not a second time if
// the film's bytes in it are wanted.
func TestPreviewFillReadsAHeaderOnce(t *testing.T) {
	name := newStyle("Film")
	at := func(r *fillRig, vol int) int64 { return r.src.plan.layout().ext[vol-1].inner }
	t.Run("its bytes are wanted", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := filmInRAR5(t)
			if cost, err := r.fill(at(r, 5), 1000); err != nil || cost.Requests != 1 {
				t.Errorf("%+v, %v", cost, err)
			}
			r.wantIDs(name, [2]int{5, 1})
			r.wantHeld(at(r, 5), 1000)
		})
	})
	t.Run("the share is full", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := filmInRAR5(t)
			r.disk.Unpin("film", "playback:live")
			if _, err := r.fill(at(r, 5), 1000); !errors.Is(err, core.ErrPreviewBusy) {
				t.Errorf("%v", err)
			}
			r.wantIDs(name)
		})
	})
	put := func(r *fillRig, change func(*segData)) {
		first := r.src.plan.vols[4]
		a := r.f.articles[postID(name(4), 1)]
		seg, err := r.e.normalize(first, 0, a.data, a.part)
		if err != nil {
			t.Fatal(err)
		}
		change(seg)
		if err := r.disk.Put("film", first.cacheSlot(0), encodeSegment(seg)); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("it is on the disk", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := filmInRAR5(t)
			put(r, func(*segData) {})
			if _, err := r.fill(1_700_000, 1000); err != nil {
				t.Error(err)
			}
			r.wantIDs(name, [2]int{5, 2})
			r.wantHeld(1_700_000, 1000)
		})
	})
	t.Run("it is on the disk, which fails for a moment", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := filmInRAR5(t)
			put(r, func(*segData) {})
			r.disk.unread = core.ErrPreviewBusy
			if _, err := r.fill(1_700_000, 1000); !errors.Is(err, core.ErrPreviewBusy) {
				t.Errorf("%v", err)
			}
			r.disk.unread = nil
			if _, err := r.fill(1_700_000, 1000); err != nil {
				t.Error(err)
			}
			r.wantIDs(name, [2]int{5, 2})
		})
	})
	t.Run("it is on the disk, which never gives it", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := filmInRAR5(t)
			put(r, func(*segData) {})
			r.disk.unread = core.ErrPreviewBusy
			for range previewReadTries {
				if _, err := r.fill(1_700_000, 1000); !errors.Is(err, core.ErrPreviewBusy) {
					t.Errorf("%v", err)
				}
			}
			looks := r.disk.looks.Load()
			for _, off := range []int64{1_700_000, 1_800_000} {
				if _, err := r.fill(off, 1000); !errors.Is(err, errors.ErrUnsupported) {
					t.Errorf("given up: %v", err)
				}
			}
			if n := r.disk.looks.Load() - looks; n != 0 {
				t.Errorf("%d more reads", n)
			}
			r.disk.unread = nil
			if _, err := r.fill(1_300_000, 1000); err != nil {
				t.Errorf("another volume: %v", err)
			}
			// It was only this play.
			r.src.Close()
			r.src = openSource(t, r.e, "film", r.doc).(*source)
			if _, err := r.fill(1_700_000, 1000); err != nil {
				t.Errorf("the next play: %v", err)
			}
			r.wantIDs(name, [2]int{4, 1}, [2]int{4, 2}, [2]int{5, 2})
		})
	})
	t.Run("it is on the disk and the share is full", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := filmInRAR5(t)
			put(r, func(*segData) {})
			r.disk.Unpin("film", "playback:live")
			if _, err := r.fill(at(r, 5), 1000); err != nil {
				t.Error(err)
			}
			if r.wantIDs(name); len(r.disk.offers) != 0 {
				t.Error("it was stored again")
			}
			r.wantHeld(at(r, 5), 1000)
		})
	})
	for what, change := range map[string]func(*segData){
		"another name":    func(seg *segData) { seg.name = "other.rar" },
		"no name":         func(seg *segData) { seg.name = "" },
		"another size":    func(seg *segData) { seg.fileSize++ },
		"other parts":     func(seg *segData) { seg.total++ },
		"a guessed place": func(seg *segData) { seg.rangeExact = false },
	} {
		t.Run("on the disk with "+what, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := filmInRAR5(t)
				put(r, change)
				if _, err := r.fill(1_700_000, 1000); !errors.Is(err, errors.ErrUnsupported) {
					t.Errorf("%v", err)
				}
				r.wantIDs(name)
			})
		})
	}
	t.Run("a play is loading it", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := filmInRAR5(t)
			r.f.fakeFetcher.mu.Lock()
			r.f.latency = time.Minute
			r.f.fakeFetcher.mu.Unlock()
			go func() { _, _ = r.src.ReadAtPrefetchContext(t.Context(), make([]byte, 10), at(r, 5)) }()
			synctest.Wait()
			if _, err := r.fill(1_700_000, 1000); core.SourceRetryAt(err).IsZero() {
				t.Errorf("%v", err)
			}
			r.wantIDs(name)
			time.Sleep(2 * time.Minute)
			if _, err := r.fill(1_700_000, 1000); err != nil {
				t.Error(err)
			}
			r.wantIDs(name, [2]int{5, 2})
		})
	})
}

// A play neither waits for a preview's header nor hears how it ended.
func TestPreviewFillOfAHeaderHoldsUpNobody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := filmInRAR5(t)
		let := make(chan struct{})
		r.f.answer = func(context.Context, string) error { <-let; return core.ErrArticleMissing }
		done := make(chan error, 1)
		go func() {
			_, err := r.fill(1_700_000, 1000)
			done <- err
		}()
		time.Sleep(previewGap)
		synctest.Wait()
		started := time.Now()
		r.play(1_700_000, 1000)
		if took := time.Since(started); took != 0 {
			t.Errorf("the play took %v", took)
		}
		close(let)
		if err := <-done; err != nil {
			t.Error(err) // the play has found it out itself by now
		}
		r.play(0, int64(len(r.data)))
	})
}

type encryptedCase struct {
	name, password string
	film           []byte
	vols           [][]byte
	part           int
	style          func(int) string
}

// encryptedCases have articles and volumes that end in the middle of a cipher block, and
// films that begin and end there.
func encryptedCases(t *testing.T) []encryptedCase {
	small := make([]byte, 8197)
	for i := range small {
		small[i] = byte(i*31 + i/13)
	}
	copy(small, []byte{0x1a, 0x45, 0xdf, 0xa3})
	film := mkvBytes(31, 200_003)
	split := func(i int) string { return fmt.Sprintf("Film.7z.%03d", i+1) }
	second := []archivetest.SevenZipFile{{Name: "Film.nfo", Data: []byte("a few letters")}, {Name: "Film.mkv", Data: film}}
	cases := []encryptedCase{
		{"7z in volumes", "Secret", readFixture(t, "7z-crypto/video.mkv"), cut(readFixture(t, "7z-crypto/content.7z"), 17_003), 1009, split},
		{"7z in volumes of one article", "Secret", readFixture(t, "7z-crypto/video.mkv"), cut(readFixture(t, "7z-crypto/content.7z"), 3003), 4000, split},
		{"7z, headers too", "Secret", readFixture(t, "7z-crypto/video.mkv"), [][]byte{readFixture(t, "7z-crypto/header.7z")}, 1009, split},
		{"7z, the film behind another file", "Secret", film, cut(buildSyntheticEncrypted7z(t, "Secret", second), 60_001), 7001, split},
		{"RAR 5", "Secret", film, [][]byte{buildSyntheticEncryptedRAR5(t, "Secret", "Film.mkv", film)}, 7001, newStyle("Film")},
	}
	for _, version := range []int{4, 5} {
		prefix := fmt.Sprintf("rar-encrypted/rar%d-headerstrue-multitrue", version)
		cases = append(cases, encryptedCase{fmt.Sprintf("RAR %d in volumes, headers too", version), "p\u0101ss\U0001F510word", small,
			[][]byte{readFixture(t, prefix+".part1.rar"), readFixture(t, prefix+".part2.rar")}, 997, newStyle("Film")})
	}
	return cases
}

// Whatever articles are on the disk, a held read gives the film as far as they go. What
// a cipher block depends on counts too.
func TestHeldReadInEncryptedArchives(t *testing.T) {
	for _, tc := range encryptedCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newEncryptedRig(t, tc.film, tc.part, tc.vols, tc.style, tc.password)
				c := heldCheck{t, r.disk.Cache, r.f.fakeFetcher, r.src, tc.film}
				size := r.src.Size()
				rng := rand.New(rand.NewPCG(1, uint64(tc.part)))
				p := r.src.plan
				// here is the brute force: a byte is here if its block and the one
				// before it are.
				here := func(off int64) bool {
					at := p.encrypted.Encryption.Offset + off
					from := max(0, at-at%16-16)
					for _, pc := range p.cipherLayout.pieces(from, at-at%16+16-from) {
						for i := range pc.n {
							pf := p.vols[pc.vol]
							if !r.disk.HasIndexedSegment("film", pf.cacheSlot(pf.locate(pc.off+i))) {
								return false
							}
						}
					}
					return true
				}
				partial := 0
				for round := range 60 {
					if round%4 == 0 && round > 0 {
						r.play(rng.Int64N(size-20), 20)
					}
					off := rng.Int64N(size)
					n := min(size-off, 1+rng.Int64N(int64(3*tc.part)))
					want := int64(0)
					for want < n && here(off+want) {
						want++
					}
					if want > 0 && want < n {
						partial++
					}
					c.held(fmt.Sprintf("round %d", round), off, n, want)
				}
				// With one article for each volume, the opening has read them all.
				if partial == 0 && len(tc.vols[0]) > tc.part {
					t.Error("no read ended in the middle")
				}
				// The last block goes on behind the film.
				r.play(0, size)
				buf := make([]byte, 100)
				n, err := r.src.ReadHeldAtContext(t.Context(), buf, size-5)
				if held := r.src.HeldFrom(size-5, 100); held != 5 || n != 5 || err != io.EOF || !bytes.Equal(buf[:5], tc.film[size-5:]) {
					t.Errorf("%d bytes at the end, %d read, %v", held, n, err)
				}
			})
		})
	}
}

func TestPreviewFillInEncryptedArchives(t *testing.T) {
	for _, tc := range encryptedCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newEncryptedRig(t, tc.film, tc.part, tc.vols, tc.style, tc.password)
				calls, size := r.f.totalCalls(), r.src.Size()
				rng := rand.New(rand.NewPCG(2, uint64(tc.part)))
				for range 25 {
					off := rng.Int64N(size)
					n := min(size-off, 1+rng.Int64N(int64(tc.part)))
					if _, err := r.fill(off, n); err != nil {
						t.Fatal(err)
					}
					r.wantHeld(off, n)
					if !r.src.PreviewReserve(off, off+n) {
						t.Error("no reserve for a play, which knows all volumes")
					}
				}
				if _, err := r.fill(0, size); err != nil {
					t.Error(err)
				}
				r.wantHeld(0, size)
				if r.f.totalCalls() != calls {
					t.Error("articles went through ordinary reads")
				}
				if ids := slices.Sorted(slices.Values(r.f.asked)); len(slices.Compact(ids)) != len(r.f.asked) {
					t.Error("an article was loaded twice")
				}
				// The disk has what was posted, not the film.
				posted := bytes.Join(tc.vols, nil)
				for _, offer := range r.disk.offers {
					middle := []byte(offer[len(offer)/2:][:32])
					if !bytes.Contains(posted, middle) || bytes.Contains(tc.film, middle) {
						t.Fatal("something else than the posted bytes was stored")
					}
				}
				r.play(0, size)
				if r.f.totalCalls() != calls {
					t.Error("the play loaded them again")
				}
				r.disk.promoted = nil
				r.src.DeliveredToPlay(0, size)
				if len(r.disk.promoted) != len(r.disk.offers) {
					t.Errorf("%d given back of %d", len(r.disk.promoted), len(r.disk.offers))
				}
			})
		})
	}
}

// Two blocks of the cipher can lie in two articles.
func TestPreviewFillBringsTheBlockBefore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tc := encryptedCases(t)[4]
		r := newEncryptedRig(t, tc.film, tc.part, tc.vols, tc.style, tc.password)
		p := r.src.plan
		// The first block that begins in the article after next.
		first := p.cipherLayout.ext[0].off
		at := (int64(10*tc.part) - first + 15) / 16 * 16
		if _, err := r.fill(at, 16); err != nil {
			t.Fatal(err)
		}
		r.wantIDs(tc.style, [2]int{1, 10}, [2]int{1, 11})
		r.wantHeld(at, 16)
		if r.disk.HasIndexedSegment("film", p.vols[0].cacheSlot(8)) {
			t.Error("more than was asked for")
		}
	})
}

// Neither the key nor the password is in anything that a preview leaves behind.
func TestPreviewKeepsTheKeyToItself(t *testing.T) {
	for _, tc := range encryptedCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newEncryptedRig(t, tc.film, tc.part, tc.vols, tc.style, tc.password)
				r.e.log = slog.New(slog.NewTextHandler(&r.log, &slog.HandlerOptions{Level: slog.LevelDebug}))
				size := r.src.Size()
				var said strings.Builder
				say := func(v ...any) { fmt.Fprintf(&said, "%v %+v\n", v, v) }
				_, err := r.fill(size/2, 100)
				say(err)
				for _, answer := range []error{core.ErrArticleMissing, core.ErrArticleCorrupt, errors.New("other")} {
					r.f.mu.Lock()
					r.f.answer = func(context.Context, string) error { return answer }
					r.f.mu.Unlock()
					_, err := r.fill(size-200, 100)
					say(err)
				}
				_, err = r.src.ReadHeldAtContext(t.Context(), make([]byte, size), 0)
				say(err, r.src.PreviewService(), r.src.Name())
				enc := *r.src.plan.encrypted.Encryption
				key := append([]byte(nil), enc.Key...)
				r.src.plan.encrypted.Encryption.Key = key[:5] // no key at all for the cipher
				n, err := r.src.ReadHeldAtContext(t.Context(), make([]byte, 100), size/2)
				if n != 0 || err == nil {
					t.Errorf("%d bytes, %v", n, err)
				}
				say(err)
				all := said.String() + r.log.String() + strings.Join(r.disk.offers, "")
				for _, secret := range []string{tc.password, string(key), hex.EncodeToString(key), base64.StdEncoding.EncodeToString(key), fmt.Sprint(key)} {
					if strings.Contains(all, secret) {
						t.Error("the key or the password got out")
					}
				}
			})
		})
	}
}

// Nothing is here before the film, behind it or in no bytes at all.
func TestHeldReadOutsideTheFilm(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tc := encryptedCases(t)[4]
		for _, r := range []*fillRig{
			newArchiveRig(t, tc.film, tc.part, [][]byte{tc.film}, func(int) string { return "Film.mkv" }),
			newEncryptedRig(t, tc.film, tc.part, tc.vols, tc.style, tc.password),
		} {
			size := r.src.Size()
			r.play(0, size)
			for _, c := range [][2]int64{{-10, 5}, {-10, 20}, {-1, size}, {0, 0}, {0, -5}, {100, -1}, {size, 5}, {size + 10, 5}} {
				if n := r.src.HeldFrom(c[0], c[1]); n != 0 {
					t.Errorf("%d bytes of %d from %d on", n, c[1], c[0])
				}
			}
			if n, err := r.src.ReadHeldAtContext(t.Context(), make([]byte, 20), -10); n != 0 || err == nil {
				t.Errorf("%d bytes from before the film, %v", n, err)
			}
			r.src.Close()
			r.e.Close()
			r.disk.Close()
		}
	})
}

// A record of another article is not decrypted either.
func TestHeldReadDecryptsTheSlotsOwnArticles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tc := encryptedCases(t)[4]
		r := newEncryptedRig(t, tc.film, tc.part, tc.vols, tc.style, tc.password)
		size, pf := r.src.Size(), r.src.plan.vols[0]
		r.play(0, size)
		begin, end, _ := pf.rangeOf(15)
		seg := &segData{begin: begin, data: tc.vols[0][end:][:end-begin], fileSize: pf.Size(), total: pf.numSlots(), name: pf.Name(), rangeExact: true}
		seg.tag(postID(tc.style(0), 17))
		if err := r.disk.Put("film", pf.cacheSlot(15), encodeSegment(seg)); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, size)
		n, err := r.src.ReadHeldAtContext(t.Context(), buf, 0)
		if n == 0 || int64(n) >= end || !errors.Is(err, core.ErrNotAvailable) || !bytes.Equal(buf[:n], tc.film[:n]) {
			t.Errorf("%d bytes up to an article from %d on, %v", n, begin, err)
		}
	})
}

// What is wrong with the archive isn't told as an article that isn't here.
func TestHeldReadTellsWhyItCannotDecrypt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tc := encryptedCases(t)[4]
		r := newEncryptedRig(t, tc.film, tc.part, tc.vols, tc.style, tc.password)
		r.play(0, r.src.Size())
		bad, enc := *r.src.plan.encrypted, *r.src.plan.encrypted.Encryption
		enc.Key = []byte("short key")
		bad.Encryption = &enc
		r.src.plan.encrypted = &bad
		n, err := r.src.ReadHeldAtContext(t.Context(), make([]byte, 100), 0)
		if n != 0 || !errors.Is(err, ErrCorrupt) || errors.Is(err, core.ErrNotAvailable) || strings.Contains(err.Error(), "short key") {
			t.Errorf("%d bytes, %v", n, err)
		}
	})
}

// A held read of an encrypted film ends where the disk begins to rest, and with its
// caller.
func TestHeldReadStopsWhileDecrypting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tc := encryptedCases(t)[4]
		r := newEncryptedRig(t, tc.film, tc.part, tc.vols, tc.style, tc.password)
		size := r.src.Size()
		r.play(0, size)
		reads := &diskReads{Cache: r.disk.Cache}
		r.e.cache = reads
		rest := func(until time.Time) {
			r.e.disk.mu.Lock()
			defer r.e.disk.mu.Unlock()
			r.e.disk.until = until
		}
		reads.before = func() { rest(time.Now().Add(time.Hour)) }
		if n, err := r.src.ReadHeldAtContext(t.Context(), make([]byte, size), 0); int64(n) == size || !errors.Is(err, core.ErrNotAvailable) || reads.reads.Load() != 1 {
			t.Errorf("%d bytes, %v, %d reads", n, err, reads.reads.Load())
		}
		rest(time.Time{})
		ctx, stop := context.WithCancel(t.Context())
		reads.reads.Store(0)
		reads.before = stop
		if n, err := r.src.ReadHeldAtContext(ctx, make([]byte, size), 0); int64(n) == size || !errors.Is(err, context.Canceled) || reads.reads.Load() != 1 {
			t.Errorf("%d bytes, %v, %d reads", n, err, reads.reads.Load())
		}
	})
}

// The whole way with the real fetcher and a news server.
func TestPreviewFillFromANewsServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := nntptest.Start(t, nntptest.Options{Pipe: true, Latency: 20 * time.Millisecond})
		r := &fillRig{t: t, f: &fillFetcher{fakeFetcher: newFakeFetcher()}, data: mkvBytes(7, fillSize)}
		r.doc = post(t, r.f.fakeFetcher, fillPart, postFile{name: "film.mkv", data: r.data})
		for id, a := range r.f.articles {
			if _, err := s.AddYenc(id, a.data, yenc.EncodeOptions{Name: a.part.Name, FileSize: a.part.FileSize, Part: a.part.Part, Total: a.part.Total, Begin: a.part.Begin}); err != nil {
				t.Fatal(err)
			}
		}
		news := usenet.New([]config.UsenetProvider{s.Provider("p", 8)}, usenet.Options{DialContext: s.Dial, Logger: slog.New(slog.DiscardHandler)})
		t.Cleanup(func() { news.Close() })
		disk := openDisk(t, t.TempDir())
		r.e = newTestEngine(t, news, disk, Options{HotBufferBytes: 1 << 20, ReadAheadMin: 1, ReadAheadMax: 1, FillPreviews: true})
		r.src = openSource(t, r.e, "film", r.doc).(*source)
		r.watch(0, 4)
		var charged int64
		ctx := core.WithQuotaBudget(t.Context(), func(_ context.Context, kind, source string, n int64) error {
			if kind != "bytes" || source != r.src.PreviewService() {
				t.Errorf("%s of %s", kind, source)
			}
			charged += n
			return nil
		})
		body := s.Stats().Commands["BODY"]
		cost, err := r.src.FillPreview(ctx, 20*fillPart, 2*fillPart)
		if err != nil || cost.Requests != 2 || cost.Received != charged || charged < 2*fillPart {
			t.Errorf("%+v, charged %d, %v", cost, charged, err)
		}
		if n := s.Stats().Commands["BODY"] - body; n != 2 {
			t.Errorf("%d BODY commands", n)
		}
		r.wantHeld(20*fillPart, 2*fillPart)
	})
}
