package debrid

import (
	"bytes"
	"cmp"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/diskroom"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/segcache"
)

// The film of these tests has 64 blocks, the last one short.
const (
	previewFilmBlocks = 64
	previewFilmSize   = (previewFilmBlocks-1)*testBlock + 777
	// where a film's host may send previews on to
	previewOtherHost = "other.example"
)

// previewShare is the disk cache, whose answers to previews a test can replace.
type previewShare struct {
	*segcache.Cache
	mu       sync.Mutex
	asked    []int64                // room, in bytes
	room     error                  // nil: the cache's own answer
	put      func(seg, n int) error // of the nth offer in all, nil or a nil error: the cache's own
	unknown  int                    // a piece that the index does not vouch for, 0 for none
	puts     int
	look     func(int)
	promoted []int
}

func (c *previewShare) HasIndexedSegment(id string, seg int) bool {
	if c.look != nil {
		c.look(seg)
	}
	return (c.unknown == 0 || seg != c.unknown) && c.Cache.HasIndexedSegment(id, seg)
}

func (c *previewShare) PreviewRoom(id string, tag [8]byte, size int64) error {
	c.mu.Lock()
	c.asked = append(c.asked, size)
	room := c.room
	c.mu.Unlock()
	if room != nil {
		return room
	}
	return c.Cache.PreviewRoom(id, tag, size)
}

func (c *previewShare) PutPreviewParts(ctx context.Context, id string, seg int, tag [8]byte, head, data []byte) error {
	c.mu.Lock()
	c.puts++
	put, n := c.put, c.puts
	c.mu.Unlock()
	if put != nil {
		if err := put(seg, n); err != nil {
			return err
		}
	}
	return c.Cache.PutPreviewParts(ctx, id, seg, tag, head, data)
}

// previewRig is a film that somebody watches. The test answers the requests for its
// previews.
type previewRig struct {
	*engineRig
	src    *httpSource
	disk   *previewShare
	other  string                                      // the server that is previewOtherHost
	answer http.HandlerFunc                            // of previews, nil: as the film's own requests
	host   string                                      // where previews go instead
	link   string                                      // of the film at the test's server, if it has another one
	carry  func(*http.Request) (*http.Response, error) // instead of the network, for previews
	mu     sync.Mutex
	ranges []string // of previews
	viewer atomic.Int64
}

// previewRefusedHost refuses every connection to a rig's film. The port that a closed
// listener leaves can belong to the server of another test a moment later.
const previewRefusedHost = "127.0.0.1:1"

func newPreviewRig(t *testing.T, provider string) *previewRig {
	t.Helper()
	h := newHarness(t, previewFilmSize, provider)
	h.cacheEverywhere(testHash)
	r := &previewRig{engineRig: &engineRig{harness: h, inner: &fakeInner{}, rel: torrentRelease("rel-e")}}
	r.media.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Preview") == "" {
			r.viewer.Add(1)
		} else {
			r.mu.Lock()
			r.ranges = append(r.ranges, strings.TrimPrefix(req.Header.Get("Range"), "bytes="))
			r.mu.Unlock()
			if r.answer != nil {
				r.answer(w, req)
				return
			}
		}
		r.media.serve(w, req)
	})
	cfg := r.svc.Config()
	cfg.ReadAheadChunks = -1
	if provider == config.DebridDebridge {
		cfg.Providers[0].BaseURL = "https://debridge.example"
	}
	r.svc.UpdateConfig(cfg)
	payload, err := r.svc.Acquire(t.Context(), r.rel)
	if err != nil {
		t.Fatal(err)
	}
	disk, err := segcache.Open(t.TempDir(), 1<<30, r.svc.log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { disk.Close() })
	if err := disk.Account(t.Context()); err != nil { // previews go by the measured room
		t.Fatal(err)
	}
	r.disk = &previewShare{Cache: disk}
	dial := egress.TCPDialer(mediaDialTimeout, 30*time.Second)
	eng := newFixtureEngine(r.svc, EngineOptions{Inner: r.inner, Cache: r.disk, HedgeDelay: -1, BlockSize: testBlock, Logger: r.svc.log,
		dialMedia: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr == previewRefusedHost {
				return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.ECONNREFUSED}
			}
			return dial(ctx, network, addr)
		},
		WrapMediaTransport: func(next http.RoundTripper) http.RoundTripper {
			return roundTripFunc(func(req *http.Request) (*http.Response, error) {
				mode, _ := req.Context().Value(fetchModeKey{}).(fetchMode)
				if mode == fetchPreview && r.carry != nil {
					return r.carry(req)
				}
				if mode == fetchPreview || req.URL.Host == "debrider.app" { // its links have this host and form alone
					req = req.Clone(req.Context())
				}
				if req.URL.Host == "debrider.app" {
					req.URL, _ = url.Parse(r.link)
				}
				if mode == fetchPreview {
					req.Header.Set("Preview", "1")
					if req.URL.Host == previewOtherHost {
						req.URL, _ = url.Parse(r.other)
					}
					req.URL.Host = cmp.Or(r.host, req.URL.Host)
				}
				return next.RoundTrip(req)
			})
		}})
	eng.previewWait = 0
	t.Cleanup(func() { eng.Close() })
	opened, err := eng.Open(t.Context(), r.rel.ID, payload)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { opened.Close() })
	r.eng, r.src = eng, opened.(*httpSource)
	if provider == config.DebridDebrider {
		r.link = r.src.f.pl.URL
		r.src.f.pl.URL = "https://debrider.app" + debriderPath + testHash + "/Movie.mp4"
	}
	if err := disk.Pin(r.rel.ID, "playback:live"); err != nil {
		t.Fatal(err)
	}
	return r
}

// watchedPreviewRig is a film whose first piece has been watched.
func watchedPreviewRig(t *testing.T, provider string) *previewRig {
	t.Helper()
	r := newPreviewRig(t, provider)
	r.watch(t, 1)
	r.rest(t)
	return r
}

func (r *previewRig) requests() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.ranges)
}

func (r *previewRig) blocks(first, end int64) []byte {
	return r.media.data[first*testBlock : min(end*testBlock, previewFilmSize)]
}

func (r *previewRig) fill(first, end int64) (core.PreviewCost, error) {
	return r.src.FillPreview(context.Background(), first*testBlock, (end-first)*testBlock)
}

// stored lists the blocks that the disk holds for previews, and checks their bytes.
func (r *previewRig) stored(t *testing.T) (blocks []int64) {
	t.Helper()
	f := r.src.f
	for idx := range f.nblocks {
		f.bmu.Lock()
		inMemory := f.heldBlockLocked(idx) != nil
		f.bmu.Unlock()
		if !r.disk.PromotePreview(f.id, f.segment(idx), f.tag) {
			continue
		}
		blocks = append(blocks, idx)
		if inMemory {
			t.Errorf("block %d is in the memory of the play", idx)
		}
		if got := f.heldOnDisk(idx); !bytes.Equal(got, r.blocks(idx, idx+1)) {
			t.Errorf("block %d has wrong bytes, %d of them", idx, len(got))
		}
	}
	return blocks
}

// rest waits until no read of the film is in work.
func (r *previewRig) rest(t *testing.T) {
	t.Helper()
	if !waitUntil(time.Minute, func() bool {
		f := r.src.f
		f.bmu.Lock()
		runs := f.runCount
		f.bmu.Unlock()
		r.eng.gate.mu.Lock()
		busy := len(r.eng.gate.busy)
		r.eng.gate.mu.Unlock()
		r.eng.mediaGate.mu.Lock()
		busy += len(r.eng.mediaGate.busy)
		r.eng.mediaGate.mu.Unlock()
		return runs == 0 && len(f.conns) == 0 && busy == 0
	}) {
		t.Fatal("the film does not come to rest")
	}
	awaitDisk(t, r.src.f)
}

func (r *previewRig) watch(t *testing.T, block int64) {
	t.Helper()
	buf := make([]byte, 100)
	if _, err := r.src.ReadAtContext(core.WithPlaybackRead(t.Context(), core.PlaybackRead{PlayID: "play"}), buf, block*testBlock); err != nil {
		t.Fatalf("the film stops at block %d: %v", block, err)
	}
	if !bytes.Equal(buf, r.blocks(block, block+1)[:100]) {
		t.Fatalf("wrong bytes at block %d", block)
	}
}

// state is everything that the engine, the account and the film remember, but for the
// notes and counts of previews.
func (r *previewRig) state() string {
	p, _ := r.src.f.payload()
	e, f, account := r.eng, r.src.f, r.eng.svc.entryByID(p.Provider)
	for _, mu := range []*sync.Mutex{&f.bmu, &e.mu, &f.mu, &e.gate.mu, &e.mediaGate.mu, &e.limit.mu, &e.providerMedia.mu, &e.torBoxMedia.mu, &e.backoff.mu, &e.mediaPauseMu, &account.mu} {
		mu.Lock()
		defer mu.Unlock()
	}
	_ = r.src.SourceDelivery() // what a read of the film noted last under its own lock
	var out strings.Builder
	dump := stateDump{out: &out, seen: map[uintptr]bool{}}
	dump.write("engine", reflect.ValueOf(e).Elem())
	dump.write("account", reflect.ValueOf(account).Elem())
	own := []string{fmt.Sprintf("rangeTraffic[%d]", fetchPreview), ".previewRefused", ".stats.bytes", ".stats.providerBytes"}
	return strings.Join(slices.DeleteFunc(strings.Split(out.String(), "\n"), func(line string) bool {
		return slices.ContainsFunc(own, func(name string) bool { return strings.Contains(line, name) })
	}), "\n")
}

// stateDump writes values as text, whatever package their types are from.
type stateDump struct {
	out  *strings.Builder
	seen map[uintptr]bool
}

func (d stateDump) write(name string, v reflect.Value) {
	switch v.Type() {
	case reflect.TypeFor[previewPace](), reflect.TypeFor[Service](), reflect.TypeFor[http.Client](), reflect.TypeFor[slog.Logger](), reflect.TypeFor[sync.WaitGroup](), reflect.TypeFor[diskroom.Room](),
		reflect.TypeFor[previewShare](), reflect.TypeFor[fakeProvider](), reflect.TypeFor[fakeInner](),
		reflect.TypeFor[sync.Mutex](), reflect.TypeFor[sync.RWMutex](), reflect.TypeFor[sync.Once]():
		return
	}
	if v.Type() == reflect.TypeFor[time.Time]() { // its fields but for the time zone
		if !v.Field(0).IsZero() || !v.Field(1).IsZero() {
			fmt.Fprintf(d.out, "%s: %d %d\n", name, v.Field(0).Uint(), v.Field(1).Int())
		}
		return
	}
	switch v.Kind() {
	case reflect.Func, reflect.Chan, reflect.UnsafePointer:
		if v.Kind() == reflect.Chan && v.Len() != 0 {
			fmt.Fprintf(d.out, "%s holds %d\n", name, v.Len())
		}
	case reflect.Pointer:
		if v.IsNil() || d.seen[v.Pointer()] {
			return
		}
		d.seen[v.Pointer()] = true
		d.write(name, v.Elem())
	case reflect.Interface:
		if !v.IsNil() && !v.Elem().Type().Implements(reflect.TypeFor[context.Context]()) {
			d.write(name, v.Elem())
		}
	case reflect.Struct:
		for i := range v.NumField() {
			d.write(name+"."+v.Type().Field(i).Name, v.Field(i))
		}
	case reflect.Map:
		var lines []string
		for it := v.MapRange(); it.Next(); {
			var key, one strings.Builder
			if it.Key().Kind() == reflect.Pointer { // which one says nothing, and it may lead back here
				key.WriteString(it.Key().Type().String())
			} else {
				stateDump{&key, map[uintptr]bool{}}.write("", it.Key())
			}
			stateDump{&one, d.seen}.write(name+"["+strings.TrimSpace(key.String())+"]", it.Value())
			if one.Len() == 0 {
				fmt.Fprintf(&one, "%s[%s]\n", name, strings.TrimSpace(key.String()))
			}
			lines = append(lines, one.String())
		}
		slices.Sort(lines)
		d.out.WriteString(strings.Join(lines, ""))
	case reflect.Slice, reflect.Array:
		if v.Kind() == reflect.Slice && v.Type().Elem().Kind() == reflect.Uint8 {
			fmt.Fprintf(d.out, "%s: %d bytes\n", name, v.Len())
			return
		}
		for i := range v.Len() {
			d.write(fmt.Sprintf("%s[%d]", name, i), v.Index(i))
		}
	default:
		if !v.IsZero() {
			fmt.Fprintf(d.out, "%s: %v\n", name, v)
		}
	}
}

// changes lists the lines that only one of two states has.
func changes(before, after string) string {
	x, y := strings.Split(before, "\n"), strings.Split(after, "\n")
	var out []string
	for _, line := range x {
		if !slices.Contains(y, line) {
			out = append(out, "- "+line)
		}
	}
	for _, line := range y {
		if !slices.Contains(x, line) {
			out = append(out, "+ "+line)
		}
	}
	return strings.Join(out, "\n")
}

func answerWith(status int, body string, header ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "video/x-matroska")
		for i := 0; i < len(header); i += 2 {
			w.Header().Set(header[i], header[i+1])
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// answerFirst sends the first n bytes of the range and goes on with then.
func (r *previewRig) answerFirst(n int, then http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		var start, end int64
		_, _ = fmt.Sscanf(req.Header.Get("Range"), "bytes=%d-%d", &start, &end)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, previewFilmSize))
		w.Header().Set("Content-Length", fmt.Sprint(end-start+1))
		w.Header().Set("Content-Type", "video/x-matroska")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(r.media.data[start : start+int64(n)])
		w.(http.Flusher).Flush()
		then(w, req)
	}
}

func abortAnswer(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }

func resetAnswer(w http.ResponseWriter, _ *http.Request) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		_ = conn.(*net.TCPConn).SetLinger(0)
		conn.Close()
	}
}

var previewProviders = []string{config.DebridRealDebrid, config.DebridTorBox, config.DebridTorrin, config.DebridAllDebrid, config.DebridPremiumize,
	config.DebridDebridLink, config.DebridOffcloud, config.DebridDebridge, config.DebridEasyDebrid, config.DebridDebrider}

// Whatever a service answers to the request for a preview, and whatever happens to its
// connection, the film beside it goes on as if nothing had been asked: no new link, no
// pause, no mark, nothing in its memory or its measured speed. A link that gives a
// preview nothing is not asked by another one.
func TestPreviewFillChangesNothingForThePlay(t *testing.T) {
	const first, end = 40, 43
	const bad = "the link gives nothing"
	for _, provider := range previewProviders {
		for _, c := range []struct {
			name    string
			answer  http.HandlerFunc
			host    string
			refused bool          // the link, for previews
			tooMany bool          // of requests, says the service
			after   time.Duration // that it names
		}{
			{name: "served"},
			{name: "bad request", answer: answerWith(400, ""), refused: true},
			{name: "unauthorized", answer: answerWith(401, ""), refused: true},
			{name: "forbidden", answer: answerWith(403, "no"), refused: true},
			{name: "forbidden, with a time", answer: answerWith(403, "", "Retry-After", "600"), refused: true},
			{name: "not found", answer: answerWith(404, ""), refused: true},
			{name: "gone", answer: answerWith(410, ""), refused: true},
			{name: "past the end", answer: answerWith(416, ""), refused: true},
			{name: "a page", answer: answerWith(200, "<html>", "Content-Type", "text/html"), refused: true},
			{name: "a page as a range", answer: answerWith(206, "<html>", "Content-Type", "text/html", "Content-Range", "bytes 0-5/6"), refused: true},
			{name: "another range", answer: answerWith(206, strings.Repeat("x", testBlock), "Content-Range", fmt.Sprintf("bytes 0-%d/%d", testBlock-1, previewFilmSize)), refused: true},
			{name: "too many requests", answer: answerWith(429, ""), tooMany: true},
			{name: "too many requests, with a time", answer: answerWith(429, "", "Retry-After", "3600"), tooMany: true, after: time.Hour},
			{name: "unavailable", answer: answerWith(503, "busy")},
			{name: "unavailable, with a time", answer: answerWith(503, "", "Retry-After", "3600"), after: time.Hour},
			{name: "server error", answer: answerWith(500, "")},
			{name: "nothing", answer: answerWith(204, "")},
			{name: "cut off", answer: func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", first*testBlock, end*testBlock-1, previewFilmSize))
				w.Header().Set("Content-Length", fmt.Sprint((end-first)*testBlock))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, "xxxx")
				w.(http.Flusher).Flush()
				panic(http.ErrAbortHandler)
			}},
			{name: "connection reset", answer: resetAnswer},
			{name: "connection refused", host: previewRefusedHost},
		} {
			t.Run(provider+"/"+c.name, func(t *testing.T) {
				t.Parallel()
				r := newPreviewRig(t, provider)
				now := time.Now()
				var advance atomic.Int64
				r.eng.now = func() time.Time { return now.Add(time.Duration(advance.Load())) }
				r.watch(t, 1)
				r.rest(t)
				link, _ := r.src.f.payload()
				account := r.provs[link.Provider]
				r.answer, r.host = c.answer, c.host
				before, calls, conns := r.state(), account.totalCalls(), r.media.conns.Load()
				stats := r.eng.Stats()

				cost, err := r.fill(first, end)

				want := core.PreviewCost{Requests: 1, Asked: (end - first) * testBlock}
				if c.host != "" { // no connection, so no request
					want = core.PreviewCost{}
				}
				want.Received = map[string]int64{"served": want.Asked, "cut off": 4}[c.name]
				if cost != want {
					t.Errorf("cost %+v, want %+v", cost, want)
				}
				if (err == nil) != (c.name == "served") || errors.Is(err, context.Canceled) || errors.Is(err, core.ErrNotAvailable) {
					t.Fatalf("fill: %v", err)
				}
				if got := errors.Is(err, core.ErrDebridThrottled); got != c.tooMany {
					t.Errorf("too many requests: %v, %v", got, err)
				}
				after := c.after
				if provider == config.DebridTorBox && c.name == "too many requests" {
					after = torBoxHostCooldown // it names no end, and this is the longest one seen
				}
				if at := core.SourceRetryAt(err); after == 0 && !at.IsZero() || after > 0 && !at.Equal(now.Add(after)) {
					t.Errorf("the service wants to be left alone until %v, want %v from now", at, after)
				}
				if was, is := before, r.state(); was != is {
					t.Errorf("changed:\n%s", changes(was, is))
				}
				if n := account.totalCalls(); n != calls {
					t.Errorf("%d calls to the service's API", n-calls)
				}
				if n := r.eng.Stats().ProviderBytes[link.Provider] - stats.ProviderBytes[link.Provider]; n != want.Received {
					t.Errorf("%d bytes counted for the account, want %d", n, want.Received)
				}
				sent := len(r.requests())
				paused := c.tooMany || strings.HasPrefix(c.name, "unavailable")
				advance.Store(int64(previewGap))
				if _, err := r.fill(50, 51); (c.refused || paused) && !errors.Is(err, core.ErrNotAvailable) || len(r.requests()) == sent != (c.refused || paused || c.host != "") {
					t.Errorf("%s: %v; the next preview: %v, %d requests before and %d now", bad, c.refused, err, sent, len(r.requests()))
				}
				r.watch(t, 30)
				if n := r.viewer.Load(); n != 2 {
					t.Errorf("%d requests for the film, want 2", n)
				}
				if n := r.media.conns.Load() - conns; n != int64(len(r.requests())) {
					t.Errorf("%d new connections for %d previews: the film goes on with its own", n, len(r.requests()))
				}
				r.answer, r.host = nil, ""
				if !c.refused {
					return
				}
				// Wait for the play's range to finish before testing the new link.
				r.rest(t)
				link.URL, link.Expires = r.media.issue("new"), link.Expires.Add(time.Hour)
				if provider == config.DebridDebrider {
					link.URL, r.link = r.src.f.pl.URL, link.URL
				}
				r.src.f.adopt(link)
				if _, err := r.fill(first, end); err != nil {
					t.Errorf("with a new link: %v", err)
				}
			})
		}
	}
}

// Only whole blocks that are missing are asked for, the first ones in a row, and the
// share is asked for the room of all of them before. Letters: m in memory, w waiting for
// the disk, d on the disk, p there for a preview, f on its way to a play, x of another
// file of the pack, a dot for nothing.
func TestPreviewFillAsksForWhatIsMissing(t *testing.T) {
	const from = 50 // the layout's first block; it ends with the film
	for _, c := range []struct {
		layout      string
		off, length int64 // from the layout's first byte on
		first, end  int64 // asked for, in blocks of the layout
	}{
		{layout: "..............", off: 0, length: 1, first: 0, end: 1},
		{layout: "..............", off: testBlock - 1, length: 2, first: 0, end: 2},
		{layout: "..............", off: testBlock, length: testBlock, first: 1, end: 2},
		{layout: "..............", off: 2*testBlock + 5, length: 3 * testBlock, first: 2, end: 6},
		{layout: "..............", off: 12 * testBlock, length: 100 * testBlock, first: 12, end: 14}, // to the short last block
		{layout: "mwdp..........", off: 0, length: 6 * testBlock, first: 4, end: 6},
		{layout: "..m...........", off: 0, length: 6 * testBlock, first: 0, end: 2},
		{layout: "..w...........", off: 0, length: 6 * testBlock, first: 0, end: 2},
		{layout: "..d...........", off: 0, length: 6 * testBlock, first: 0, end: 2},
		{layout: "..p...........", off: 0, length: 6 * testBlock, first: 0, end: 2},
		{layout: "ff.f..........", off: 0, length: 6 * testBlock, first: 2, end: 3},
		{layout: "mwdpf.........", off: 0, length: 5 * testBlock},
		{layout: "x.............", off: testBlock, length: testBlock, first: 1, end: 2},
		{layout: "..x...........", off: 0, length: 4 * testBlock},
		{layout: ".............x", off: 12 * testBlock, length: 2 * testBlock},
	} {
		for _, kept := range []bool{false, true} { // a kept file has places of its own in the cache
			t.Run(fmt.Sprintf("%s from %d for %d, kept %v", c.layout, c.off, c.length, kept), func(t *testing.T) {
				r := watchedPreviewRig(t, config.DebridRealDebrid)
				f := r.src.f
				if kept {
					f.part = 7
				}
				var before []int64
				for i, what := range c.layout {
					idx := int64(from + i)
					data := bytes.Clone(r.blocks(idx, idx+1))
					f.bmu.Lock()
					switch what {
					case 'm':
						f.mem.Add(idx, data)
					case 'w':
						if f.writing == nil {
							f.writing = map[int64]*blockWrite{}
						}
						f.writing[idx] = &blockWrite{data: data, done: make(chan struct{})}
					case 'f':
						f.flights[idx] = &blockFlight{done: make(chan struct{})}
					}
					f.bmu.Unlock()
					var err error
					switch what {
					case 'd':
						f.store(idx, data)
					case 'x':
						err = r.disk.PutParts(f.id, f.segment(idx), []byte("another!"), data)
					case 'p':
						before = append(before, idx)
						err = r.disk.PutPreviewParts(t.Context(), f.id, f.segment(idx), f.tag, f.tag[:], data)
					}
					if err != nil {
						t.Fatal(err)
					}
				}

				r.disk.look = func(seg int) {
					if c.end > 0 && seg > f.segment(from+c.end) {
						t.Errorf("looked at segment %d past the first missing run", seg)
					}
				}
				cost, err := r.src.FillPreview(t.Context(), from*testBlock+c.off, c.length)
				r.disk.look = nil
				if c.end == 0 && strings.Contains(c.layout, "f") && r.src.HeldFrom(from*testBlock+c.off, c.length) == c.length {
					t.Error("what the play is loading counts as here")
				}

				if strings.Contains(c.layout, "x") && c.end == 0 {
					if !errors.Is(err, errors.ErrUnsupported) {
						t.Fatalf("another file: %v", err)
					}
				} else if err != nil {
					t.Fatalf("fill: %v", err)
				}
				var ranges []string
				var room []int64
				var want core.PreviewCost
				if c.end > 0 {
					start, end := (from+c.first)*testBlock, min((from+c.end)*testBlock, previewFilmSize)
					ranges = []string{fmt.Sprintf("%d-%d", start, end-1)}
					room = []int64{end - start + 8*(c.end-c.first)}
					want = core.PreviewCost{Requests: 1, Asked: end - start, Received: end - start}
				}
				if got := r.requests(); !slices.Equal(got, ranges) || !slices.Equal(r.disk.asked, room) || cost != want {
					t.Errorf("asked for %v with room for %v at a cost of %+v, want %v, %v, %+v", got, r.disk.asked, cost, ranges, room, want)
				}
				traffic := &r.eng.rangeTraffic[fetchPreview]
				if traffic.requests.Load() != int64(want.Requests) || traffic.delivered.Load() != want.Received || traffic.discarded.Load() != 0 {
					t.Errorf("counted %d requests, %d bytes stored and %d thrown away", traffic.requests.Load(), traffic.delivered.Load(), traffic.discarded.Load())
				}
				f.bmu.Lock()
				flights, writing := len(f.flights), len(f.writing)
				f.bmu.Unlock()
				if flights != strings.Count(c.layout, "f") || writing != strings.Count(c.layout, "w") {
					t.Error("it shows among what the play loads")
				}
				for i := c.first; i < c.end; i++ {
					before = append(before, from+i)
				}
				slices.Sort(before)
				if got := r.stored(t); !slices.Equal(got, before) {
					t.Errorf("blocks %v for previews, want %v", got, before)
				}
			})
		}
	}
	t.Run("in an archive that is not compressed", func(t *testing.T) {
		r := watchedPreviewRig(t, config.DebridTorBox)
		outer := append(bytes.Repeat([]byte("h"), 100), r.media.data...)
		r.src.f.mu.Lock()
		r.src.f.pl.Zip = &ZipMember{DataOffset: 100, OuterSize: int64(len(outer))}
		r.src.f.mu.Unlock()
		r.answer = func(w http.ResponseWriter, req *http.Request) {
			http.ServeContent(w, req, "pack.zip", time.Time{}, bytes.NewReader(outer))
		}
		if _, err := r.fill(20, 22); err != nil {
			t.Fatal(err)
		}
		if got := r.stored(t); !slices.Equal(got, []int64{20, 21}) {
			t.Errorf("stored %v", got)
		}
	})
	t.Run("outside of the film", func(t *testing.T) {
		r := watchedPreviewRig(t, config.DebridRealDebrid)
		for _, span := range [][2]int64{{-1, 10}, {previewFilmSize, 1}, {0, 0}, {0, -1}} {
			if cost, err := r.src.FillPreview(t.Context(), span[0], span[1]); !errors.Is(err, core.ErrNotAvailable) || cost != (core.PreviewCost{}) {
				t.Errorf("%v: %+v, %v", span, cost, err)
			}
		}
	})
}

// What the share answers decides: no room, no request; a block is offered again while
// the share is busy, up to a limit; what is there already is passed over.
func TestPreviewFillGoesByTheShare(t *testing.T) {
	always := func(err error) func(int, int) error { return func(int, int) error { return err } }
	for _, c := range []struct {
		name     string
		room     error
		put      func(r *previewRig) func(seg, n int) error
		want     error
		requests int
		puts     int
		stored   []int64
	}{
		{name: "no room", room: core.ErrPreviewBusy, want: core.ErrPreviewBusy},
		{name: "full before send", room: core.ErrPreviewFull, want: core.ErrPreviewFull},
		{name: "room", requests: 1, puts: 3, stored: []int64{40, 41, 42}},
		{name: "busy for a while", put: func(*previewRig) func(int, int) error {
			return func(_, n int) error {
				if n < previewStoreTries {
					return core.ErrPreviewBusy
				}
				return nil
			}
		}, requests: 1, puts: previewStoreTries + 2, stored: []int64{40, 41, 42}},
		{name: "busy for long", put: func(*previewRig) func(int, int) error {
			return func(seg, _ int) error {
				if seg == 41 {
					return core.ErrPreviewBusy
				}
				return nil
			}
		}, want: core.ErrPreviewBusy, requests: 1, puts: 1 + previewStoreTries, stored: []int64{40}},
		{name: "full", put: func(*previewRig) func(int, int) error { return always(core.ErrPreviewFull) }, want: core.ErrPreviewFull, requests: 1, puts: 1},
		{name: "the disk fails", put: func(*previewRig) func(int, int) error { return always(io.ErrShortWrite) }, want: io.ErrShortWrite, requests: 1, puts: 1},
		{name: "taken by the play", put: func(r *previewRig) func(int, int) error {
			return func(seg, _ int) error {
				if seg == 41 {
					r.src.f.store(41, r.blocks(41, 42))
				}
				return nil
			}
		}, requests: 1, puts: 3, stored: []int64{40, 42}},
		{name: "taken by another file", put: func(r *previewRig) func(int, int) error {
			return func(seg, _ int) error {
				if seg == 41 {
					return r.disk.PutParts(r.src.f.id, 41, []byte("another!"), []byte("x"))
				}
				return nil
			}
		}, requests: 1, puts: 3, stored: []int64{40, 42}},
		{name: "taken by what the index does not vouch for", put: func(r *previewRig) func(int, int) error {
			r.src.f.store(41, r.blocks(41, 42))
			r.disk.unknown = 41
			return nil
		}, want: core.ErrNotAvailable, requests: 1, puts: 2, stored: []int64{40}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := watchedPreviewRig(t, config.DebridRealDebrid)
			r.disk.room = c.room
			if c.put != nil {
				r.disk.put = c.put(r)
			}
			cost, err := r.fill(40, 43)
			traffic := &r.eng.rangeTraffic[fetchPreview]
			kept := int64(len(c.stored) * testBlock)
			if traffic.delivered.Load() != kept || traffic.discarded.Load() != cost.Received-kept {
				t.Errorf("counted %d kept, %d discarded, want %d and %d", traffic.delivered.Load(), traffic.discarded.Load(), kept, cost.Received-kept)
			}
			if !errors.Is(err, c.want) || (err == nil) != (c.want == nil) {
				t.Errorf("fill: %v, want %v", err, c.want)
			}
			if n := len(r.requests()); n != c.requests || r.disk.puts != c.puts {
				t.Errorf("%d requests and %d offers, want %d and %d", n, r.disk.puts, c.requests, c.puts)
			}
			if got := r.stored(t); !slices.Equal(got, c.stored) {
				t.Errorf("stored %v, want %v", got, c.stored)
			}
		})
	}
}

// begin starts a fill of four blocks, whose answer stops in the third one until end is
// closed or the client goes.
func (r *previewRig) begin(t *testing.T) (done chan error, goOn chan struct{}) {
	t.Helper()
	done, goOn = make(chan error, 1), make(chan struct{})
	r.answer = r.answerFirst(2*testBlock+100, func(w http.ResponseWriter, req *http.Request) {
		select {
		case <-goOn:
			_, _ = w.Write(r.blocks(40, 44)[2*testBlock+100:])
		case <-req.Context().Done():
		}
	})
	go func() {
		_, err := r.fill(40, 44)
		done <- err
	}()
	if !waitUntil(time.Minute, func() bool { return len(done) > 0 || r.disk.Listed(r.src.f.id, 41) }) || len(done) > 0 {
		t.Fatal("the fill does not come to its second block")
	}
	return done, goOn
}

// Whatever a play asks for ends a fill, and so does everything after which its link or
// its bytes are of no use any more. What was complete by then stays.
func TestPreviewFillEnds(t *testing.T) {
	read := func(read func(s *httpSource, ctx context.Context, p []byte, off int64) (int, error)) func(*testing.T, *previewRig) {
		return func(t *testing.T, r *previewRig) {
			buf := make([]byte, 100)
			if _, err := read(r.src, t.Context(), buf, 20*testBlock); err != nil || !bytes.Equal(buf, r.blocks(20, 21)[:100]) {
				t.Errorf("the play's read: %v", err)
			}
		}
	}
	for name, end := range map[string]func(*testing.T, *previewRig){
		"a read of the film":            read((*httpSource).ReadAtContext),
		"a read of a direct play":       read((*httpSource).ReadAtConcurrentContext),
		"what a play fetches ahead":     read((*httpSource).ReadAtPrefetchContext),
		"a look at the film's index":    read((*httpSource).ReadMetadataAtContext),
		"the play goes to another copy": func(_ *testing.T, r *previewRig) { r.src.Close() },
		"the source retires":            func(_ *testing.T, r *previewRig) { r.src.StopFetching() },
		"the server stops":              func(_ *testing.T, r *previewRig) { r.eng.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			r := watchedPreviewRig(t, config.DebridRealDebrid)
			done, _ := r.begin(t)
			end(t, r)
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Errorf("fill: %v", err)
			}
			if got := r.stored(t); name != "the server stops" && !slices.Equal(got, []int64{40, 41}) {
				t.Errorf("stored %v, want the two complete blocks", got)
			}
		})
	}
	for name, change := range map[string]func(*previewRig, Payload){
		"a new link":        func(r *previewRig, p Payload) { p.Expires = p.Expires.Add(time.Hour); r.src.f.adopt(p) },
		"an expired link":   func(r *previewRig, _ Payload) { r.src.f.markLinkExpired(r.src.f.gen) },
		"a pause of a play": func(r *previewRig, p Payload) { _ = r.src.f.pauseMedia(p.Provider, p.URL, 503, time.Minute) },
	} {
		t.Run(name, func(t *testing.T) {
			r := watchedPreviewRig(t, config.DebridRealDebrid)
			done, goOn := r.begin(t)
			p, _ := r.src.f.payload()
			change(r, p)
			close(goOn)
			if err := <-done; !errors.Is(err, core.ErrNotAvailable) {
				t.Errorf("fill: %v", err)
			}
			if got := r.stored(t); !slices.Equal(got, []int64{40, 41, 42}) {
				t.Errorf("stored %v, want those complete when it was noticed", got)
			}
		})
	}
	t.Run("its caller", func(t *testing.T) {
		r := watchedPreviewRig(t, config.DebridRealDebrid)
		ctx, cancel := context.WithCancel(t.Context())
		r.answer = r.answerFirst(10, func(_ http.ResponseWriter, req *http.Request) {
			cancel()
			<-req.Context().Done()
		})
		if _, err := r.src.FillPreview(ctx, 40*testBlock, testBlock); !errors.Is(err, context.Canceled) {
			t.Errorf("fill: %v", err)
		}
	})
	t.Run("a broken connection", func(t *testing.T) {
		r := watchedPreviewRig(t, config.DebridRealDebrid)
		r.answer = r.answerFirst(2*testBlock+100, abortAnswer)
		cost, err := r.fill(40, 44)
		if !errors.Is(err, core.ErrSourceUnavailable) || cost != (core.PreviewCost{Requests: 1, Asked: 4 * testBlock, Received: 2*testBlock + 100}) {
			t.Errorf("fill: %+v, %v", cost, err)
		}
		if traffic := &r.eng.rangeTraffic[fetchPreview]; traffic.delivered.Load() != 2*testBlock || traffic.discarded.Load() != 100 {
			t.Errorf("counted %d bytes stored and %d thrown away", traffic.delivered.Load(), traffic.discarded.Load())
		}
		if got := r.stored(t); !slices.Equal(got, []int64{40, 41}) {
			t.Errorf("stored %v", got)
		}
	})
}

// hangingBody neither gives bytes nor closes before the test lets it.
type hangingBody struct{ reading, let chan struct{} }

func (b hangingBody) Read([]byte) (int, error) {
	b.reading <- struct{}{}
	<-b.let
	return 0, io.ErrUnexpectedEOF
}
func (b hangingBody) Close() error { <-b.let; return nil }

// The play's request goes out and is served while the connection of the preview hangs,
// even with all connections of the host in use by plays.
func TestPlayDoesNotWaitForAPreview(t *testing.T) {
	r := watchedPreviewRig(t, config.DebridRealDebrid)
	body := hangingBody{make(chan struct{}), make(chan struct{})}
	r.carry = func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusPartialContent, Request: req, ContentLength: testBlock, Body: body,
			Header: http.Header{"Content-Range": {fmt.Sprintf("bytes %d-%d/%d", 40*testBlock, 41*testBlock-1, previewFilmSize)}}}, nil
	}
	done := make(chan error, 1)
	go func() {
		_, err := r.fill(40, 41)
		done <- err
	}()
	<-body.reading
	p, _ := r.src.f.payload()
	addr := dialAddr(p.URL)
	var releases []func()
	for range defaultHostConnections - 1 {
		release, ok := r.eng.gate.tryAcquire(addr)
		if !ok {
			t.Fatal("the preview has a place of the plays")
		}
		releases = append(releases, release)
	}
	r.watch(t, 20)
	select {
	case err := <-done:
		t.Errorf("the preview did not hang: %v", err)
	default:
	}
	// Nor does another preview begin before that one is gone.
	if _, err := r.fill(50, 51); !errors.Is(err, core.ErrNotAvailable) {
		t.Errorf("a second preview: %v", err)
	}
	close(body.let)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("fill: %v", err)
	}
	for _, release := range releases {
		release()
	}
}

// Nothing is sent while anything speaks against it.
func TestPreviewFillStaysAway(t *testing.T) {
	state := func(r *previewRig) *providerDialState {
		return r.eng.providerMedia.stateLocked(r.eng.mediaRoute("torbox-0"))
	}
	for name, trouble := range map[string]func(r *previewRig, p Payload){
		"nothing": nil,
		"a pause of the file": func(r *previewRig, p Payload) {
			f := r.src.f
			f.mediaPauseKey, f.mediaPause = mediaPauseKey(p.Provider, p.URL), mediaPause{until: r.eng.now().Add(time.Minute)}
		},
		"a pause of the service": func(r *previewRig, p Payload) {
			r.src.f.mediaHealthyKey = mediaPauseKey(p.Provider, p.URL) // the play itself may go on
			_ = r.eng.pauseMedia(p.Provider, "", 503, time.Minute)
		},
		"a pause of background work": func(r *previewRig, p Payload) { _ = r.eng.pauseBackgroundMedia(p.Provider, p.URL, 503, time.Minute) },
		"a pause of the account": func(r *previewRig, p Payload) {
			account := r.eng.svc.entryByID(p.Provider)
			account.mu.Lock()
			account.until = r.eng.now().Add(time.Minute)
			account.mu.Unlock()
		},
		"a host that is down": func(r *previewRig, p Payload) {
			for range hostDownAfter {
				r.eng.backoff.failure(urlHost(p.URL), time.Now())
			}
		},
		"fewer connections":   func(r *previewRig, p Payload) { r.eng.reduceHostCap(p, p.URL) },
		"a refused link":      func(r *previewRig, p Payload) { r.src.f.markLinkExpired(r.src.f.gen) },
		"an expired link":     func(r *previewRig, p Payload) { r.src.f.pl.Expires = r.eng.now().Add(-time.Second) },
		"no link":             func(r *previewRig, p Payload) { r.src.f.pl.URL = "" },
		"a link of an add-on": func(r *previewRig, p Payload) { r.src.f.pl.Kind = KindHTTP },
		"a pause of the TorBox host": func(r *previewRig, p Payload) {
			u, _ := url.Parse(p.URL)
			r.eng.torBoxMedia.hosts = map[string]*torBoxMediaHost{torBoxMediaHostKey(u): {pausedUntil: r.eng.now().Add(time.Minute), changed: make(chan struct{})}}
		},
		"a refusal a moment ago": func(r *previewRig, _ Payload) { state(r).paceUntil = time.Now().Add(time.Minute) },
		"a refusal that a play has yet to try again": func(r *previewRig, _ Payload) {
			state(r).retryAt = r.eng.now().Add(-time.Minute)
		},
		"a compressed archive":             func(r *previewRig, _ Payload) { r.src.f.pl.Zip = &ZipMember{Method: 8} },
		"three connections to the host":    func(r *previewRig, p Payload) { r.eng.limit.open[dialAddr(p.URL)] = 3 },
		"seven connections to the service": func(r *previewRig, _ Payload) { state(r).open = providerConnections - 1 },
		"seven requests to the service":    func(r *previewRig, _ Payload) { state(r).requests = providerConnections - previewRoom + 1 },
		"two requests to the host":         func(r *previewRig, p Payload) { r.eng.gate.busy[dialAddr(p.URL)] = 2 },
		"two requests of all plays":        func(r *previewRig, _ Payload) { r.eng.mediaGate.busy[mediaBudget] = 2 },
		"a play that asks right now":       func(r *previewRig, p Payload) { r.eng.gate.beginForeground(dialAddr(p.URL)) },
		"the end of the server":            func(r *previewRig, _ Payload) { r.eng.Close() },
		"the end of the film":              func(r *previewRig, _ Payload) { r.src.Close() },
		"other servers that play": func(r *previewRig, _ Payload) {
			r.eng.svc.clusterMu.Lock()
			defer r.eng.svc.clusterMu.Unlock()
			r.eng.svc.node = clusterbus.NewHub().Node("a")
		},
		"no cache on the disk": func(r *previewRig, _ Payload) { r.eng.cache = segcache.OpenPassThrough("", r.svc.log) },
	} {
		t.Run(name, func(t *testing.T) {
			r := watchedPreviewRig(t, config.DebridTorBox)
			p, _ := r.src.f.payload()
			if trouble != nil {
				trouble(r, p)
			}
			cost, err := r.fill(40, 41)
			if trouble == nil {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if !errors.Is(err, core.ErrNotAvailable) || cost != (core.PreviewCost{}) || len(r.requests()) != 0 {
				t.Errorf("%v at a cost of %+v after %d requests", err, cost, len(r.requests()))
			}
		})
	}
}

// A play can always open one more connection beside a preview's and send two more
// requests. An idle connection is a place that a play has.
func TestPreviewLeavesPlaysTheirPlaces(t *testing.T) {
	const addr = "host.example:443"
	for limit := range 9 {
		for busy := range limit + 1 {
			for idle := range limit + 1 - busy {
				c := newConnCap(limit)
				e := &Engine{limit: c, gate: newHostGate(c), mediaGate: newHostGate(c), providerMedia: newProviderMediaBudget(), now: time.Now}
				if busy+idle > 0 {
					c.open[addr], e.gate.busy[addr] = busy+idle, busy
				}
				want := busy+idle+1 <= limit-1 && busy+1 <= limit-2
				if got := e.previewPlace(previewRoute{}, "https://host.example/film"); got != want {
					t.Errorf("limit %d, %d busy and %d idle: %v, want %v", limit, busy, idle, got, want)
				}
			}
		}
	}
}

// The film's host may send a request on to another one. A preview follows only if nothing
// speaks against that one either. A host that has no place right now says nothing about
// the link, and gets another chance.
func TestPreviewFillFollowsRedirects(t *testing.T) {
	for _, provider := range previewProviders {
		for _, c := range []struct {
			name    string
			trouble func(r *previewRig, raw string)
			want    error
		}{
			{name: "fine"},
			{name: "down", trouble: func(r *previewRig, raw string) {
				for range hostDownAfter {
					r.eng.backoff.failure(urlHost(raw), time.Now())
				}
			}, want: core.ErrNotAvailable},
			{name: "busy", trouble: func(r *previewRig, raw string) { r.eng.gate.busy[dialAddr(raw)] = 2 }, want: core.ErrNotAvailable},
			{name: "from a remembered edge", trouble: func(r *previewRig, _ string) {
				r.src.f.mu.Lock()
				defer r.src.f.mu.Unlock()
				r.src.f.pl.OnReplayEdge = true
			}, want: core.ErrSourceUnavailable},
		} {
			t.Run(provider+"/"+c.name, func(t *testing.T) {
				t.Parallel()
				r := watchedPreviewRig(t, provider)
				var there atomic.Int64
				other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					there.Add(1)
					if req.Header.Get("Referer") != "" {
						t.Error("the other host is told the link")
					}
					http.ServeContent(w, req, "f.mkv", time.Time{}, bytes.NewReader(r.media.data))
				}))
				defer other.Close()
				var advance atomic.Int64
				r.eng.now = func() time.Time { return time.Now().Add(time.Duration(advance.Load())) }
				r.other = other.URL
				raw := "https://" + previewOtherHost + "/film"
				r.answer = answerWith(302, "", "Location", raw)
				if c.trouble != nil {
					c.trouble(r, raw)
				}
				for range 2 {
					before := len(r.requests()) + int(there.Load())
					advance.Add(int64(previewGap))
					cost, err := r.fill(40, 42)
					sent := len(r.requests()) + int(there.Load()) - before
					if cost.Requests != sent || cost.Asked != int64(sent)*2*testBlock {
						t.Errorf("%d requests reached the hosts, cost %+v", sent, cost)
					}
					if (err == nil) != (c.want == nil) || !errors.Is(err, c.want) {
						t.Fatalf("fill: %v, want %v", err, c.want)
					}
					if c.want == core.ErrSourceUnavailable {
						c.want = core.ErrNotAvailable // that link leads nowhere, so it is not asked again
					}
				}
				if want := c.want == nil; there.Load() == 1 != want {
					t.Errorf("%d requests at the other host", there.Load())
				}
				if want := map[string]int{"fine": 1, "from a remembered edge": 1, "down": 2, "busy": 2}[c.name]; len(r.requests()) != want {
					t.Errorf("%d requests at the film's host, want %d", len(r.requests()), want)
				}
			})
		}
	}
}

func (c *previewShare) PromotePreview(id string, seg int, tag [8]byte) bool {
	if !c.Cache.PromotePreview(id, seg, tag) {
		return false
	}
	c.promoted = append(c.promoted, seg)
	return true
}

// Reading a preview's block gives nothing back. Its bytes going out to a play does, for
// each block that has some of them, once.
func TestDeliveredPreviewsAreGivenBack(t *testing.T) {
	r := watchedPreviewRig(t, config.DebridRealDebrid)
	if _, err := r.fill(60, 64); err != nil {
		t.Fatal(err)
	}
	r.watch(t, 60)
	r.rest(t)
	for _, c := range []struct {
		off, length int64
		want        []int
	}{
		{61 * testBlock, 0, nil},
		{61 * testBlock, -1, nil},
		{30 * testBlock, testBlock, nil},
		{60*testBlock + 5, 1, []int{60}},
		{60 * testBlock, testBlock, nil},
		{61*testBlock - 1, 2 * testBlock, []int{61, 62}},
		{62 * testBlock, 100 * testBlock, []int{63}},
		{0, previewFilmSize, nil},
	} {
		r.disk.promoted = nil
		r.src.DeliveredToPlay(c.off, c.length)
		if got := r.disk.promoted; !slices.Equal(got, c.want) {
			t.Errorf("%d bytes from %d on: %v given back, want %v", c.length, c.off, got, c.want)
		}
	}
	if got := r.stored(t); got != nil {
		t.Errorf("%v are still previews", got)
	}
	r.eng.cache = newMemCache() // has no share for previews
	r.src.DeliveredToPlay(0, previewFilmSize)
}

// hangingLook is a disk that hangs at the first look at one piece. As in the cache, what
// touches the disk holds the piece's lock, and the index has none.
type hangingLook struct {
	*previewShare
	piece        int
	lock         sync.RWMutex
	begun        atomic.Bool
	looking, let chan struct{}
}

func (c *hangingLook) look(seg int) {
	if seg == c.piece && c.begun.CompareAndSwap(false, true) {
		close(c.looking)
		<-c.let
	}
}

func (c *hangingLook) Has(id string, seg int) bool {
	c.lock.RLock()
	defer c.lock.RUnlock()
	c.look(seg)
	return c.previewShare.Has(id, seg)
}

func (c *hangingLook) Peek(id string, seg, n int) ([]byte, int64, bool) {
	c.lock.RLock()
	defer c.lock.RUnlock()
	c.look(seg)
	return c.previewShare.Peek(id, seg, n)
}

func (c *hangingLook) ReadIndexedSegment(id string, seg int) ([]byte, bool) {
	c.lock.RLock()
	defer c.lock.RUnlock()
	c.look(seg)
	return c.previewShare.ReadIndexedSegment(id, seg)
}

func (c *hangingLook) HasIndexedSegment(id string, seg int) bool {
	c.look(seg)
	return c.previewShare.HasIndexedSegment(id, seg)
}

func (c *hangingLook) GetContext(ctx context.Context, id string, seg int) ([]byte, bool) {
	c.lock.RLock()
	defer c.lock.RUnlock()
	return c.previewShare.GetContext(ctx, id, seg)
}

func (c *hangingLook) PutParts(id string, seg int, head, data []byte) error {
	c.lock.Lock()
	defer c.lock.Unlock()
	return c.previewShare.PutParts(id, seg, head, data)
}

// While a preview looks at a piece, a play writes it and reads it, however long the look
// takes.
func TestPlayUsesAPieceThatAPreviewLooksAt(t *testing.T) {
	r := watchedPreviewRig(t, config.DebridRealDebrid)
	f := r.src.f
	f.store(40, r.blocks(40, 41))
	disk := &hangingLook{previewShare: r.disk, piece: f.segment(40), looking: make(chan struct{}), let: make(chan struct{})}
	r.eng.cache = disk
	filled, played := make(chan error, 1), make(chan struct{})
	go func() {
		_, err := r.fill(40, 42)
		filled <- err
	}()
	<-disk.looking
	go func() {
		defer close(played)
		f.store(40, r.blocks(40, 41))
		buf := make([]byte, 100)
		if _, err := r.src.ReadAtContext(t.Context(), buf, 40*testBlock); err != nil || !bytes.Equal(buf, r.blocks(40, 41)[:100]) {
			t.Errorf("the play's read: %v", err)
		}
	}()
	if !waitUntil(10*time.Second, func() bool {
		select {
		case <-played:
			return true
		default:
			return false
		}
	}) {
		t.Error("the play waits for the preview's look")
	}
	close(disk.let)
	<-played
	if err := <-filled; err != nil {
		t.Errorf("fill: %v", err)
	}
	if got, want := r.requests(), []string{fmt.Sprintf("%d-%d", 41*testBlock, 42*testBlock-1)}; !slices.Equal(got, want) {
		t.Errorf("asked for %v, want %v", got, want)
	}
}

// Check the first dial with the engine's own transports. On TorBox the
// engine only records the request once a connection has been handed over.
func TestPreviewGivesWayAtEveryRequest(t *testing.T) {
	for _, provider := range previewProviders {
		t.Run(provider, func(t *testing.T) {
			r := newPreviewRig(t, provider)
			p, _ := r.src.f.payload()
			e := r.eng
			if provider != config.DebridDebrider { // the fixture routes its fixed origin locally
				e = NewEngine(r.svc, EngineOptions{HedgeDelay: -1})
				defer e.Close()
				defer e.hc.CloseIdleConnections()
			}
			f := e.newFile(r.rel.ID, p)
			defer f.cancel()
			for _, request := range []string{"play", "speed test"} {
				t.Run(request, func(t *testing.T) {
					ctx := safefetch.WithTrustedOrigin(t.Context(), p.URL)
					fill, done := (&httpSource{f: f, ctx: ctx}).beginPreview(ctx)
					defer done()
					dialed := false
					ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
						GetConn: func(string) {
							dialed = true
							if fill.Err() == nil {
								t.Error("preview still running at dial")
							}
						},
					})
					if request == "speed test" {
						e.svc.entryByID(p.Provider).rememberSpeedSample(e.now(), f.id, p)
						e.SpeedTest(ctx, p.Provider, false)
					} else {
						body, _, _, err := f.rangeGet(ctx, 0, testBlock-1, true)
						if err != nil {
							t.Fatal(err)
						}
						body.Close()
					}
					if !dialed {
						t.Error("no connection requested")
					}
				})
			}
		})
	}
}

// A refusal already received keeps its meaning and time when a play cuts in.
func TestPreviewKeepsRefusal(t *testing.T) {
	for _, provider := range previewProviders {
		for _, status := range []int{429, 503} {
			t.Run(fmt.Sprintf("%s/%d", provider, status), func(t *testing.T) {
				t.Parallel()
				r := newPreviewRig(t, provider)
				now := time.Now()
				r.eng.now = func() time.Time { return now }
				r.watch(t, 1)
				r.rest(t)
				r.carry = func(req *http.Request) (*http.Response, error) {
					r.eng.previewGivesWay()
					return &http.Response{Request: req, StatusCode: status, Header: http.Header{"Retry-After": {"60"}}, Body: http.NoBody}, nil
				}
				_, err := r.fill(40, 41)
				if errors.Is(err, core.ErrDebridThrottled) != (status == 429) || !core.SourceRetryAt(err).Equal(now.Add(time.Minute)) {
					t.Errorf("refusal lost: %v", err)
				}
			})
		}
	}
}

type previewReader func([]byte) (int, error)

func (read previewReader) Read(p []byte) (int, error) { return read(p) }

// A complete block gets one offer even on cancellation. No next block,
// no wait for room, and only the reader closes the body.
func TestPreviewCompleteBlock(t *testing.T) {
	for _, c := range []struct {
		name   string
		cut    bool
		refuse error
	}{
		{name: "served"},
		{name: "interrupted", cut: true},
		{name: "interrupted and full", cut: true, refuse: core.ErrPreviewFull},
		{name: "interrupted and busy", cut: true, refuse: core.ErrPreviewBusy},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := watchedPreviewRig(t, config.DebridRealDebrid)
			var closes atomic.Int32
			bodies := newBodyLog()
			bodies.onClose = func() { closes.Add(1) }
			var request context.Context
			r.carry = func(req *http.Request) (*http.Response, error) {
				request = req.Context()
				data := bytes.NewReader(r.blocks(40, 42))
				body := &closeBody{log: bodies, Reader: previewReader(func(p []byte) (int, error) {
					n, err := data.Read(p)
					if c.cut {
						r.eng.previewGivesWay()
					}
					return n, err
				})}
				return &http.Response{Request: req, StatusCode: 206, ContentLength: 2 * testBlock, Body: body,
					Header: http.Header{"Content-Range": {fmt.Sprintf("bytes %d-%d/%d", 40*testBlock, 42*testBlock-1, previewFilmSize)}}}, nil
			}
			if c.refuse != nil {
				r.disk.put = func(int, int) error { return c.refuse }
			}
			cost, err := r.fill(40, 42)
			want, puts := []int64{40, 41}, 2
			var wantErr error
			if c.cut {
				wantErr = context.Canceled
				want, puts = want[:1], 1
				if c.refuse != nil {
					if c.refuse == core.ErrPreviewFull {
						wantErr = c.refuse
					}
					want = nil
				}
			}
			if !errors.Is(err, wantErr) || cost.Received != int64(puts*testBlock) || r.disk.puts != puts {
				t.Errorf("cost %+v, %v, %d offers, want %d", cost, err, r.disk.puts, puts)
			}
			if got := r.stored(t); !slices.Equal(got, want) {
				t.Errorf("stored %v, want %v", got, want)
			}
			if closes.Load() != 1 || request.Err() == nil {
				t.Errorf("body closed %d times, request error %v", closes.Load(), request.Err())
			}
		})
	}
}

// On a stall the watchdog cancels only the request. The reader owns Close.
func TestPreviewStallCancelsRequest(t *testing.T) {
	r := watchedPreviewRig(t, config.DebridRealDebrid)
	p, gen := r.src.f.payload()
	synctest.Test(t, func(t *testing.T) {
		bodies := newBodyLog()
		r.carry = func(req *http.Request) (*http.Response, error) {
			body := &closeBody{log: bodies, Reader: previewReader(func([]byte) (int, error) {
				select {
				case <-req.Context().Done():
					return 0, req.Context().Err()
				case <-bodies.closed:
					return 0, io.ErrClosedPipe
				}
			})}
			return &http.Response{Request: req, StatusCode: 206, Body: body,
				Header: http.Header{"Content-Range": {fmt.Sprintf("bytes 0-%d/%d", testBlock-1, previewFilmSize)}}}, nil
		}
		ctx := context.WithValue(t.Context(), fetchModeKey{}, fetchPreview)
		body, err := r.src.f.askForPreview(ctx, p, gen, 0, testBlock-1, &core.PreviewCost{})
		if err != nil {
			t.Fatal(err)
		}
		defer body.Close()
		if _, err := body.Read(make([]byte, 1)); !errors.Is(err, errBodyStalled) || ctx.Err() != nil {
			t.Fatalf("read: %v, caller: %v", err, ctx.Err())
		}
		select {
		case <-bodies.closed:
			t.Error("watchdog closed the body")
		default:
		}
	})
}

// Preview connections speak HTTP/1.1 even when either end of a redirect
// offers HTTP/2. The play still negotiates HTTP/2 on the same host.
func TestPreviewTLS(t *testing.T) {
	r := watchedPreviewRig(t, config.DebridRealDebrid)
	var servers [2]*httptest.Server
	roots := x509.NewCertPool()
	for i := range servers {
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path != "/play" && req.ProtoMajor != 1 {
				t.Errorf("preview used %s", req.Proto)
			}
			if req.URL.Path == "/hop" {
				http.Redirect(w, req, servers[1-i].URL, 302)
				return
			}
			http.ServeContent(w, req, "film.mkv", time.Time{}, bytes.NewReader(r.media.data))
		}))
		server.EnableHTTP2 = i == 1
		server.StartTLS()
		defer server.Close()
		roots.AddCert(server.Certificate())
		servers[i] = server
	}
	// Give only these clients the test servers' CA.
	base := http.DefaultTransport
	tr := base.(*http.Transport).Clone()
	tr.TLSClientConfig.RootCAs = roots
	http.DefaultTransport = tr
	var advance atomic.Int64
	e := NewEngine(r.svc, EngineOptions{Cache: r.disk, BlockSize: testBlock, Now: func() time.Time { return time.Now().Add(time.Duration(advance.Load())) }})
	http.DefaultTransport = base
	defer e.Close()
	defer e.hc.CloseIdleConnections()
	ctx := safefetch.WithTrustedHosts(t.Context(), []string{"127.0.0.1"})
	p, _ := r.src.f.payload()
	for i, srv := range servers {
		for j, path := range []string{"/", "/hop"} {
			p.URL = srv.URL + path
			f := e.newFile(r.rel.ID, p)
			src := &httpSource{f: f, ctx: f.ctx}
			advance.Add(int64(previewGap))
			cost, err := src.FillPreview(ctx, int64(40+2*i+j)*testBlock, testBlock)
			f.cancel()
			if err != nil || cost.Requests != j+1 || cost.Received != testBlock {
				t.Errorf("HTTP/%d%s: %+v, %v", i+1, path, cost, err)
			}
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/play", nil)
		resp, err := e.hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.ProtoMajor != i+1 {
			t.Errorf("play used %s, want HTTP/%d", resp.Proto, i+1)
		}
	}
}

// A canceled fill ends a dial or a silent handshake without waiting for
// the peer. Even an interrupted connection sets the pace for the next fill.
func TestPreviewCancelsDial(t *testing.T) {
	for _, stage := range []string{"dial", "socks5", "tls"} {
		t.Run(stage, func(t *testing.T) {
			r := watchedPreviewRig(t, config.DebridRealDebrid)
			synctest.Test(t, func(t *testing.T) {
				e := NewEngine(r.svc, EngineOptions{Cache: r.disk, BlockSize: testBlock})
				defer e.Close()
				p, _ := r.src.f.payload()
				p.URL = "https://host.example/film"
				s := &httpSource{f: e.newFile(r.rel.ID, p), ctx: t.Context()}
				client, peer := net.Pipe()
				defer peer.Close()
				defer client.Close()
				started, closed := make(chan struct{}), make(chan struct{})
				peerDone := make(chan struct{})
				defer close(peerDone)
				tr := &http.Transport{DialContext: wrapPreviewDial(func(ctx context.Context, _, _ string) (net.Conn, error) {
					if stage == "dial" {
						close(started)
						select {
						case <-ctx.Done():
							close(closed)
						case <-peerDone:
						}
						return nil, context.Canceled
					}
					return client, nil
				})}
				if stage == "socks5" {
					tr.Proxy = http.ProxyURL(&url.URL{Scheme: "socks5", Host: "proxy.example:1080"})
				}
				if stage != "dial" {
					go func() {
						_, err := peer.Read(make([]byte, 4096))
						if err != nil {
							t.Error(err)
						}
						close(started)
						_, _ = io.Copy(io.Discard, peer)
						close(closed)
					}()
				}
				e.previewClient = &http.Client{Transport: tr}
				start := time.Now()
				done := make(chan error, 1)
				go func() {
					cost, err := s.FillPreview(t.Context(), 40*testBlock, testBlock)
					if cost != (core.PreviewCost{}) {
						t.Errorf("cost during setup: %+v", cost)
					}
					done <- err
				}()
				select {
				case <-started:
				case err := <-done:
					t.Fatalf("no connection started: %v", err)
				}
				e.previewGivesWay()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				synctest.Wait()
				select {
				case <-closed:
				default:
					t.Error("connection setup outlived the request")
				}
				// No charge for setup, but the gap still runs from the first dial.
				sent := false
				e.previewClient.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
					sent = true
					return nil, io.ErrUnexpectedEOF
				})
				next := start.Add(previewGap)
				if cost, err := s.FillPreview(t.Context(), 41*testBlock, testBlock); sent || cost != (core.PreviewCost{}) || core.SourceRetryAt(err) != next {
					t.Fatalf("after interrupted setup: %+v, %v", cost, err)
				}
				time.Sleep(time.Until(next))
				if _, err := s.FillPreview(t.Context(), 41*testBlock, testBlock); !sent {
					t.Errorf("next fill blocked: %v", err)
				}
			})
		})
	}
}

// A handed-off write may finish after cancellation returns to the caller.
// Charge the handoff even if the writer reports failure.
func TestPreviewWriteInProgress(t *testing.T) {
	for _, failure := range []error{nil, io.ErrClosedPipe} {
		r := watchedPreviewRig(t, config.DebridRealDebrid)
		r.carry = func(req *http.Request) (*http.Response, error) {
			trace := httptrace.ContextClientTrace(req.Context())
			trace.GotConn(httptrace.GotConnInfo{})
			if failure != nil && trace.WroteRequest != nil {
				trace.WroteRequest(httptrace.WroteRequestInfo{Err: failure})
			}
			r.eng.previewGivesWay()
			return nil, context.Canceled
		}
		want := core.PreviewCost{Requests: 1, Asked: testBlock}
		if cost, err := r.fill(40, 41); cost != want || !errors.Is(err, context.Canceled) {
			t.Errorf("write %v: %+v, %v, want %+v", failure, cost, err, want)
		}
	}
}

// Play interrupts a preview before a pause, admission or backoff. A retry,
// a hedge and an edge probe can each meet a new preview.
func TestPreviewBeforePlayWaits(t *testing.T) {
	for _, provider := range previewProviders {
		r := newPreviewRig(t, provider)
		link, _ := r.src.f.payload()
		for _, wait := range []string{"file", "direct", "hedge", "probe", "backoff", "pause", "retry"} {
			t.Run(provider+"/"+wait, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					e := NewEngine(r.svc, EngineOptions{Logger: r.svc.log})
					defer e.Close()
					p := link
					if wait == "direct" {
						p.Kind, p.URL = KindHTTP, r.media.URL
						p.Link, p.Origin = p.URL, p.URL
					}
					ctx, cancel := context.WithCancel(e.providerMediaContext(t.Context(), p.Provider, p.URL))
					defer cancel()
					f := e.newFile(r.rel.ID, p)
					defer f.cancel()
					s := &httpSource{f: f, ctx: ctx}
					fill, end := s.beginPreview(ctx)
					defer func() { end() }()
					if wait == "hedge" || wait == "probe" {
						e.providerMedia.stateLocked(e.mediaRoute(p.Provider)).requests = providerConnections
					}
					switch wait {
					case "retry":
						e.delay = -1
						e.hc.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
							end()
							fill, end = s.beginPreview(ctx)
							return nil, core.ErrStreamLimit
						})
					case "file", "direct":
						f.conns = make(chan struct{})
					case "backoff", "hedge":
						u, _ := url.Parse(p.URL)
						e.backoff.hosts[u.Host] = &hostBackoffState{until: time.Now().Add(time.Hour)}
					case "pause":
						f.mediaPauseKey, f.mediaPause = mediaPauseKey(p.Provider, p.URL), mediaPause{until: time.Now().Add(time.Hour), status: 503}
					}
					done := make(chan struct{})
					go func() {
						defer close(done)
						if wait == "probe" {
							e.probeLink(ctx, p.URL, 0, p.Size)
						} else if body, _, _, _ := f.rangeGet(ctx, 0, 1, true); body != nil {
							body.Close()
						}
					}()
					synctest.Wait()
					if wait == "hedge" {
						// The primary is already waiting. Start a fresh fill
						// and let the hedge reach provider admission.
						end()
						fill, end = s.beginPreview(ctx)
						time.Sleep(e.delay)
						synctest.Wait()
					}
					if (wait == "hedge" || wait == "probe") && e.providerMedia.requestWaiters.Load() == 0 {
						t.Error("did not reach provider admission")
					}
					if wait != "pause" {
						select {
						case <-done:
							t.Error("play did not wait")
						default:
						}
					}
					if fill.Err() == nil {
						t.Error("preview still running")
					}
					cancel()
					<-done
				})
			})
		}
	}
}

// A preview has its own connection. Finishing it cannot free a playback slot.
func TestPreviewLeavesIdlePlayConnectionsAlone(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	e := NewEngine(nil, EngineOptions{})
	defer e.Close()
	addr := dialAddr(server.URL)
	e.limit.open[addr] = e.limit.limit
	e.limit.waiters[addr] = []*dialWaiter{{}}
	e.limit.closeIdle = func() { t.Error("preview swept idle playback connections") }
	ctx := safefetch.WithTrustedOrigin(t.Context(), server.URL)
	ctx = context.WithValue(ctx, previewRequestKey{}, ctx)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	resp, err := e.previewClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
}

// A gap before a piece from a previous play must not hide a bad piece.
func TestPreviewRestart(t *testing.T) {
	for _, tc := range []struct {
		name               string
		gap, other, broken bool
	}{
		{"present", false, false, false}, {"gap", true, false, false}, {"another file", true, true, false}, {"damaged", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			open := func() *segcache.Cache {
				disk, err := segcache.Open(dir, 1<<30, nil)
				if err != nil {
					t.Fatal(err)
				}
				if err = disk.Account(t.Context()); err != nil {
					t.Fatal(err)
				}
				return disk
			}
			disk := open()
			s := previewTestFile(t, config.DebridRealDebrid, EngineOptions{Cache: disk})
			f := s.f
			tag := f.tag
			if tc.other {
				tag[0]++
			}
			for _, i := range []int64{41, 42} {
				if err := disk.PutParts(f.id, f.segment(i), tag[:], make([]byte, testBlock)); err != nil {
					t.Fatal(err)
				}
			}
			if err := disk.Close(); err != nil {
				t.Fatal(err)
			}
			if tc.broken {
				files, _ := filepath.Glob(filepath.Join(dir, "data", "*", "*", "42.seg"))
				if len(files) != 1 {
					t.Fatalf("segment files %v", files)
				}
				if err := os.WriteFile(files[0], make([]byte, 16+8+testBlock), 0600); err != nil {
					t.Fatal(err)
				}
			}
			disk = open()
			defer disk.Close()
			if err := disk.Pin(f.id, "playback:live"); err != nil {
				t.Fatal(err)
			}
			s = previewTestFile(t, config.DebridRealDebrid, EngineOptions{Cache: disk})
			s.f.e.previewClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if got := req.Header.Get("Range"); got != fmt.Sprintf("bytes=%d-%d", 40*testBlock, 41*testBlock-1) {
					t.Errorf("asked for %s", got)
				}
				return previewAnswer(req, 500, ""), nil
			})}
			start := int64(41 * testBlock)
			if tc.gap {
				start -= testBlock
			}
			cost, err := s.FillPreview(t.Context(), start, 43*testBlock-start)
			switch {
			case tc.other || tc.broken:
				if !errors.Is(err, errors.ErrUnsupported) || cost.Requests != 0 {
					t.Fatalf("unusable piece: %+v %v", cost, err)
				}
			default:
				if !s.PreviewReserve(41*testBlock, 43*testBlock) || tc.gap != (cost.Requests == 1) || !tc.gap && err != nil {
					t.Fatalf("verified pieces: %+v %v", cost, err)
				}
			}
		})
	}
}
