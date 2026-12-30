package stream

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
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
		{"encrypted", func(r *fillRig) { r.src.plan.encrypted = new(archive.Member) }, false},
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

// Only the volumes that a play has looked at have a place that is known for sure.
func TestPreviewFillInArchives(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &fillRig{t: t, f: &fillFetcher{fakeFetcher: newFakeFetcher()}, data: mkvBytes(21, 3_000_000)}
		vols := buildRAR(t, []archivetest.RARFile{{Name: "Film/Film.mkv", Data: r.data}}, archivetest.RAROptions{Version: 5, VolumeSize: 400_000, NewNumbering: true})
		r.doc = postVolumes(t, r.f.fakeFetcher, 70_001, vols, newStyle("Film"))
		r.open(t.TempDir())
		for _, off := range []int64{0, 390_000, 780_000} { // the beginning of three volumes
			if _, err := r.src.ReadAtPrefetchContext(t.Context(), make([]byte, 20_000), off); err != nil {
				t.Fatal(err)
			}
		}
		synctest.Wait()
		calls := r.f.totalCalls()
		if cost, err := r.fill(550_000, 100_000); err != nil || cost.Requests < 2 {
			t.Errorf("a volume that is known: %+v, %v", cost, err)
		}
		r.wantHeld(550_000, 100_000)
		n := len(r.f.asked)
		if _, err := r.fill(2_000_000, 100_000); !errors.Is(err, errors.ErrUnsupported) {
			t.Errorf("one that is not: %v", err)
		}
		if len(r.f.asked) != n || r.f.totalCalls() != calls {
			t.Error("something was asked for")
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
