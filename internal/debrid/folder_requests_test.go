package debrid

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/webfolder"
)

// farService has a film that is much larger than what a play reads ahead. It is
// in memory, for a test in a synctest bubble.
type farService struct {
	*testing.T
	engine *Engine
	file   webfolder.File
	opened atomic.Int64 // the folder's file

	mu         sync.Mutex
	asked      []farRequest
	open, most int
	takes      time.Duration        // to answer
	mib        time.Duration        // for each to arrive
	refuse     func(from int64) int // the status, 0 is none
	redirect   string               // to another host, which has the film
	gives      int64                // at most, for one request
	size       int64                // of the film
	changed    byte                 // of the film's bytes
}

type farRequest struct{ from, mib int64 } // from is in MiB as well

const farSize = 1 << 30

func newFarService(t *testing.T, cache core.SegmentCache) *farService {
	r := &farService{T: t, takes: 300 * time.Millisecond, mib: 10 * time.Millisecond, gives: farSize, size: farSize}
	svc := NewService(config.Debrid{}, Options{Logger: slog.New(slog.DiscardHandler)})
	svc.direct.init()
	client := &http.Client{Transport: roundTripFunc(r.answer), CheckRedirect: dropHeadersAcrossOrigins}
	svc.direct.primary, svc.direct.hedge, svc.direct.open, svc.direct.preview = client, client, client, client
	r.engine = NewEngine(svc, EngineOptions{Cache: cache, Logger: svc.log})
	t.Cleanup(func() {
		_ = r.engine.Close()
		svc.Close()
	})
	address, err := webfolder.Parse("http://nas/dav", "", "")
	if err != nil {
		t.Fatal(err)
	}
	r.file = webfolder.File{
		Grant: webfolder.Grant{Address: address, Number: 1}, Rel: "far.mkv", Name: "far.mkv", ReleaseID: "local:1:7", Size: farSize,
		Open: func(context.Context) (core.MediaSource, error) {
			r.opened.Add(1)
			return nil, errors.New("not needed")
		},
	}
	return r
}

func (r *farService) answer(req *http.Request) (*http.Response, error) {
	if r.redirect != "" && req.URL.String() != r.redirect {
		return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {r.redirect}}, Body: http.NoBody, Request: req}, nil
	}
	var from, to int64
	_, _ = fmt.Sscanf(req.Header.Get("Range"), "bytes=%d-%d", &from, &to)
	r.mu.Lock()
	r.asked = append(r.asked, farRequest{from >> 20, (to + 1 - from) >> 20})
	r.open++
	r.most = max(r.most, r.open)
	refuse := r.refuse
	r.mu.Unlock()
	to = min(to, from+r.gives-1)
	trace := httptrace.ContextClientTrace(req.Context())
	if trace != nil && trace.GotConn != nil {
		time.Sleep(time.Microsecond) // no time at all isn't measured
		trace.GotConn(httptrace.GotConnInfo{Reused: true})
	}
	over := sync.OnceFunc(func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.open--
	})
	select {
	case <-time.After(r.takes):
	case <-req.Context().Done():
		over()
		return nil, req.Context().Err()
	}
	if refuse != nil {
		if status := refuse(from >> 20); status != 0 {
			over()
			return &http.Response{StatusCode: status, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
		}
	}
	if trace != nil && trace.GotFirstResponseByte != nil {
		trace.GotFirstResponseByte()
	}
	h := http.Header{"Content-Range": {fmt.Sprintf("bytes %d-%d/%d", from, to, r.size)}}
	body := &farBody{ctx: req.Context(), film: io.LimitedReader{R: &patterned{size: r.size, off: from}, N: to + 1 - from}, over: over, mib: r.mib, changed: r.changed}
	return &http.Response{StatusCode: http.StatusPartialContent, Header: h, ContentLength: to + 1 - from, Body: body, Request: req}, nil
}

type farBody struct {
	ctx     context.Context
	film    io.LimitedReader
	over    func()
	mib     time.Duration
	changed byte
}

func (b *farBody) Read(p []byte) (int, error) {
	n, err := b.film.Read(p[:min(len(p), 64<<10)])
	select {
	case <-time.After(time.Duration(int64(b.mib) * int64(n) >> 20)):
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	}
	if b.changed != 0 {
		for i := range p[:n] {
			p[i] ^= b.changed
		}
	}
	if b.film.N == 0 {
		b.over() // the service has sent everything
	}
	return n, err
}

// Close takes as long as a connection may.
func (b *farBody) Close() error {
	time.Sleep(5 * time.Millisecond)
	b.over()
	return nil
}

// piece is a part of the film that comes with the comparison, once wait returns.
func (r *farService) piece(off, n int64, wait func(context.Context) error) *webfolder.Piece {
	return webfolder.LoadPiece(r.Context(), off, n, r.size, func(ctx context.Context) (webfolder.Range, error) {
		if wait != nil {
			if err := wait(ctx); err != nil {
				return webfolder.Range{}, err
			}
		}
		return webfolder.Range{Body: io.NopCloser(bytes.NewReader(farBytes(off, n))), Length: n, Size: farSize}, nil
	})
}

func (r *farService) play() *FolderSource {
	r.Helper()
	src, err := r.engine.OpenFolder(r.Context(), r.file)
	if err != nil {
		r.Fatal(err)
	}
	r.Cleanup(func() { _ = src.Close() })
	return src
}

// requests returns what the service was asked for since the last time, and how
// many requests there were at a time.
func (r *farService) requests() (asked []farRequest, most int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	asked, most = r.asked, r.most
	r.asked, r.most = nil, r.open
	return asked, most
}

// plays reads n MiB from the MiB at on, each in a response of its own.
func (r *farService) plays(src *FolderSource, at, n int64) {
	r.Helper()
	for ; n > 0; n, at = n-1, at+1 {
		ctx, done := context.WithCancel(core.WithDirectSeekRead(r.Context(), core.DirectSeekRead{Length: 1 << 20}))
		got := make([]byte, 1<<20)
		_, err := src.ReadAtConcurrentContext(ctx, got, at<<20)
		done()
		if err != nil || !bytes.Equal(got, farBytes(at<<20, 1<<20)) {
			r.Fatalf("MiB %d: %v", at, err)
		}
	}
}

// A player may ask for a film in small pieces. The service behind the folder
// still gets few large requests, and never more than two at a time.
func TestFolderFilmAsksForMuchAtOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		rate  int64
		mib   time.Duration
		gives int64 // MiB for one request
		least int64 // MiB of the first request after a jump
	}{
		"a fast service":         {rate: 2 << 20, mib: 10 * time.Millisecond, least: 16},
		"a slow service":         {rate: 20 << 20, mib: 100 * time.Millisecond, least: 16},
		"a service that gives 3": {rate: 2 << 20, mib: 10 * time.Millisecond, gives: 3, least: 3},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newFarService(t, newMemCache())
				r.mib = tc.mib
				size := int64(16)
				if tc.gives > 0 {
					r.gives, size = tc.gives<<20, tc.gives
				}
				r.file.Start = r.piece(0, 1<<20, nil)
				r.file.Tail = r.piece(farSize-1<<20, 1<<20, nil)
				src := r.play()
				src.SetPlaybackRate(tc.rate)
				time.Sleep(time.Second)
				if tc.gives > 0 {
					r.plays(src, 900, 1) // Ether learns it
				}
				r.requests()
				for _, at := range []int64{100, 400, 700} { // two jumps
					r.plays(src, at, 16)
					var all, first int64
					asked, most := r.requests()
					for _, a := range asked {
						if all += a.mib; a.from == at {
							first = a.mib
						}
						if a.mib > size && tc.gives > 0 {
							t.Errorf("a server that gives %d was asked for %d", tc.gives, a.mib)
						}
					}
					if first < tc.least || len(asked) > int(all/size)+2 {
						t.Errorf("for 16 pieces at %d the service was asked %v", at, asked)
					}
					if most > folderRequests {
						t.Errorf("%d requests at a time after a jump to %d", most, at)
					}
				}
			})
		})
	}
}

// A request that goes on without its reader ends with the next jump, before the
// new one is sent, and with the play.
func TestFolderFilmKnowsItsRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newFarService(t, newMemCache())
		r.mib = 100 * time.Millisecond
		src := r.play()
		src.SetPlaybackRate(2 << 20)
		for i := range int64(6) { // dragging the seek bar
			r.plays(src, 100+i*100, 1)
			if _, most := r.requests(); most > folderRequests {
				t.Errorf("%d requests at a time at jump %d", most, i)
			}
		}
		if err := src.Close(); err != nil {
			t.Error(err)
		}
		r.mu.Lock()
		if r.open != 0 {
			t.Errorf("%d requests go on after the play", r.open)
		}
		r.mu.Unlock()
	})
	for name, end := range map[string]func(*FolderSource){
		"stopped": (*FolderSource).StopFetching,
		"closed":  func(s *FolderSource) { _ = s.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newFarService(t, newMemCache())
				ended := make(chan struct{})
				r.file.Tail = r.piece(farSize-1<<20, 1<<20, func(ctx context.Context) error {
					defer close(ended)
					<-ctx.Done()
					return ctx.Err()
				})
				src := r.play()
				done := make(chan struct{})
				go func() {
					defer close(done)
					_, _ = src.ReadMetadataAtContext(t.Context(), make([]byte, 100), farSize-50)
				}()
				time.Sleep(time.Second)
				end(src)
				synctest.Wait()
				select {
				case <-ended:
				default:
					t.Error("the end of the film is still loading")
				}
				<-done
				r.web(t, src)
				if asked, _ := r.requests(); len(asked) != 0 {
					t.Errorf("asked %v after the end", asked)
				}
			})
		})
	}
	synctest.Test(t, func(t *testing.T) { // the play leaves while the end hangs
		r := newFarService(t, newMemCache())
		r.file.Tail = r.piece(farSize-1<<20, 1<<20, func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() })
		src := r.play()
		began := time.Now()
		if _, err := src.ReadMetadataAtContext(t.Context(), make([]byte, 50), farSize-50); !errors.Is(err, core.ErrSourceUnavailable) || time.Since(began) != folderWait {
			t.Errorf("after %v: %v", time.Since(began), err)
		}
		if asked, _ := r.requests(); len(asked) != 0 {
			t.Errorf("asked %v after the play had left", asked)
		}
	})
}

// web reads from the address beside the way back.
func (r *farService) web(t *testing.T, src *FolderSource) {
	t.Helper()
	for _, read := range []folderRead{src.web.ReadAtContext, src.web.ReadMetadataAtContext, src.web.ReadAtPrefetchContext, src.door(src.web.ReadAtContext, true)} {
		if _, err := read(t.Context(), make([]byte, 100), 500<<20); err == nil {
			t.Error("something was read")
		}
	}
	if _, started := src.web.f.startRun(src.web.ctx, 7, 1, fetchReadAhead, false); started {
		t.Error("a request started")
	}
}

// Such a service often takes half a second for an answer. A second request for the
// same place would only make it busier.
func TestFolderFilmAsksASlowServiceOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newFarService(t, newMemCache())
		r.takes = 2 * defaultHedgeDelay
		r.plays(r.play(), 100, 1)
		asked, _ := r.requests()
		if n := len(slices.DeleteFunc(slices.Clone(asked), func(a farRequest) bool { return a.from != 100 })); n != 1 {
			t.Errorf("asked %v", asked)
		}
	})
}

// A service that refused another play's request a moment ago has answered since,
// so the next play may come from it.
func TestFolderFilmOpensAfterARefusal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newFarService(t, newMemCache())
		link, _ := r.file.Grant.File(r.file.Rel)
		_ = r.engine.pauseMedia(folderPauses, link, http.StatusTooManyRequests, time.Minute)
		r.plays(r.play(), 100, 1)
	})
}

// A service that is busy says so in different ways, itself or the server that it
// sends Ether to. The player's read asks once more, what is read ahead waits, and
// nobody goes back to the folder for it.
func TestFolderFilmOfABusyService(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		redirects bool
	}{
		{"an empty answer", http.StatusOK, false}, {"an empty answer after a redirect", http.StatusOK, true},
		{"429", http.StatusTooManyRequests, false}, {"429 after a redirect", http.StatusTooManyRequests, true},
		{"503", http.StatusServiceUnavailable, false}, {"503 after a redirect", http.StatusServiceUnavailable, true},
	} {
		once := func(r *farService, at int64) (refused *atomic.Int64) {
			refused = new(atomic.Int64)
			r.mu.Lock()
			defer r.mu.Unlock()
			r.refuse = func(from int64) int {
				if from != at || refused.Add(1) > 1 {
					return 0
				}
				return tc.status
			}
			return refused
		}
		run := func(what string, test func(t *testing.T, r *farService)) {
			t.Run(tc.name+", "+what, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r := newFarService(t, newMemCache())
					if tc.redirects {
						r.redirect = "http://cdn.example/far.mkv"
					}
					test(t, r)
				})
			})
		}
		run("once", func(t *testing.T, r *farService) {
			src := r.play()
			for i, at := range []int64{100, 300, 500} { // the first one before the server is known
				refused := once(r, at)
				read := src.ReadMetadataAtContext
				if i > 0 {
					read = src.ReadAtContext
				}
				if _, err := read(t.Context(), make([]byte, 100), at<<20); err != nil || refused.Load() != 2 {
					t.Errorf("at %d: %v, asked %d times", at, err, refused.Load())
				}
			}
			if src.web.f.linkFails != 0 || r.opened.Load() != 0 {
				t.Errorf("the link failed %d times, the folder was opened %d times", src.web.f.linkFails, r.opened.Load())
			}
		})
		run("for what is read ahead", func(t *testing.T, r *farService) {
			src := r.play()
			src.SetPlaybackRate(2 << 20)
			refused := once(r, 116)
			r.plays(src, 100, 20) // over the place that was refused
			if asked, _ := r.requests(); refused.Load() == 0 || r.opened.Load() != 0 || len(asked) > 6 {
				t.Errorf("refused %d times, asked %v, the folder opened %d times", refused.Load(), asked, r.opened.Load())
			}
		})
		run("for what follows the start", func(t *testing.T, r *farService) {
			r.file.Start = r.piece(0, 3<<20, nil)
			once(r, 3)
			src := r.play()
			r.plays(src, 0, 1)
			synctest.Wait()
			if asked, _ := r.requests(); len(asked) != 0 {
				t.Errorf("for the header alone the service was asked %v", asked)
			}
			r.plays(src, 1, 1)
			time.Sleep(time.Minute)
			if asked, _ := r.requests(); !slices.Equal(asked, []farRequest{{3, 16}}) {
				t.Errorf("without a reader the service was asked %v", asked)
			}
			r.plays(src, 2, 2)
			if r.opened.Load() != 0 {
				t.Error("the folder was opened")
			}
		})
		run("for good", func(t *testing.T, r *farService) {
			r.refuse = func(int64) int { return tc.status }
			src := r.play()
			for _, tc := range []struct {
				name   string
				read   folderRead
				folder bool
			}{{"beside", src.ReadAtPrefetchContext, false}, {"play", src.ReadAtContext, true}} {
				began := time.Now()
				_, err := tc.read(t.Context(), make([]byte, 100), 100<<20)
				synctest.Wait()
				if !errors.Is(err, core.ErrSourceUnavailable) || (r.opened.Load() > 0) != tc.folder {
					t.Errorf("%s: %v, the folder was opened %d times", tc.name, err, r.opened.Load())
				}
				// Two answers for the read, and the half second between them.
				if asked, _ := r.requests(); len(asked) > 3 || time.Since(began) > 2*r.takes+folderAgain+time.Millisecond {
					t.Errorf("%s: a busy service was asked %v in %v", tc.name, asked, time.Since(began))
				}
			}
		})
	}
}

// The service behind a folder shares nothing with links and debrid titles on the same
// server: no pause, no limit after a refusal and no pace of the thumbnails.
func TestFolderSharesNothingWithItsServer(t *testing.T) {
	const cdn = "http://cdn.example/far.mkv"
	for name, tc := range map[string]struct{ address, host string }{
		"itself":                     {"http://nas/dav", "http://nas/dav/far.mkv"},
		"after a redirect":           {"http://nas/dav", cdn},
		"a debrid service":           {"http://1.real-debrid.com/dav", "http://1.real-debrid.com/dav/far.mkv"},
		"a redirect to such a one":   {"http://nas/dav", "http://1.download.real-debrid.com/far.mkv"},
		"a debrid service redirects": {"http://1.real-debrid.com/dav", cdn},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newFarService(t, &farCache{held: map[int]farBlock{}})
				r.engine.previewLinks = true
				address, err := webfolder.Parse(tc.address, "", "")
				if err != nil {
					t.Fatal(err)
				}
				r.file.Grant.Address = address
				if own, _ := address.File("far.mkv"); own != tc.host {
					r.redirect = tc.host
				}
				src := r.play()
				f, server := src.web.f, dialAddr(tc.host)
				link := Payload{Kind: KindHTTP, MediaLink: true, Link: tc.host, URL: tc.host}
				shared := []string{r.engine.previewRoute(link).key, config.DebridRealDebrid}
				others := func() error {
					err := errors.Join(r.engine.checkMediaPause("", tc.host), r.engine.checkBackgroundMediaPause("", tc.host),
						r.engine.checkMediaPause("account", tc.host), r.engine.checkBackgroundMediaPause("account", tc.host))
					if n, _ := r.engine.limit.current(server); n != defaultHostConnections {
						err = errors.Join(err, fmt.Errorf("%d connections", n))
					}
					if n := r.engine.linkPlays.running(server); n != 0 {
						err = errors.Join(err, fmt.Errorf("%d requests count for it", n))
					}
					for _, key := range shared {
						if _, held := r.engine.previewPace.services.Load(key); held {
							err = errors.Join(err, fmt.Errorf("thumbnails of %s are held", key))
						}
					}
					return err
				}
				r.refuse = func(int64) int { return http.StatusTooManyRequests }
				_, _ = src.ReadAtPrefetchContext(t.Context(), make([]byte, 100), 100<<20)
				if err := others(); err != nil {
					t.Errorf("after a refused read: %v", err)
				}
				if n, _ := f.e.limit.current(f.pl.limitKey(server)); n != 1 {
					t.Errorf("the folder's own service has %d connections", n)
				}
				time.Sleep(6 * time.Minute)
				cost, _ := src.FillPreview(t.Context(), 300<<20, 1<<20)
				if err := others(); err != nil || cost.Requests == 0 {
					t.Errorf("after a refused thumbnail (%d requests): %v", cost.Requests, err)
				}
				if r.engine.previewRoute(f.pl).mayAsk(r.engine, tc.host) && r.engine.previewPace.nextFor(src.PreviewService()).IsZero() {
					t.Error("the folder's own service has no pause")
				}
				time.Sleep(10 * time.Minute)
				r.refuse = nil
				f.mu.Lock()
				f.mediaHealthyKey = ""
				f.mu.Unlock()
				for _, provider := range []string{"", "account"} {
					_ = r.engine.pauseMedia(provider, tc.host, http.StatusTooManyRequests, time.Minute)
					_ = r.engine.pauseBackgroundMedia(provider, tc.host, http.StatusTooManyRequests, time.Minute)
				}
				r.engine.reduceHostCap(link, tc.host)
				for _, key := range shared {
					r.engine.previewPace.refused(key, &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"60"}}}, time.Now())
				}
				if cost, err := src.FillPreview(t.Context(), 400<<20, 1<<20); err != nil || cost.Received == 0 {
					t.Errorf("a thumbnail waits for others: %d bytes, %v", cost.Received, err)
				}
				if n, _ := f.e.limit.current(f.pl.limitKey(server)); n < folderRequests {
					t.Errorf("a refusal of others leaves %d connections", n)
				}
				r.plays(src, 200, 1)
				if src.way.left.Load() {
					t.Error("the play left the address")
				}
			})
		})
	}
}

// A read ends with its caller, not when another reader jumps.
func TestFolderReadOutlivesAJump(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newFarService(t, newMemCache())
		r.takes = time.Second
		src := r.play()
		var both sync.WaitGroup
		for i, at := range []int64{100 << 20, 500 << 20, 900 << 20} {
			both.Go(func() {
				time.Sleep(time.Duration(i) * 300 * time.Millisecond)
				got := make([]byte, 1000)
				if _, err := src.ReadAtContext(t.Context(), got, at); err != nil || !bytes.Equal(got, farBytes(at, 1000)) {
					t.Errorf("at %d: %v", at, err)
				}
			})
		}
		both.Wait()
		if src.way.left.Load() || r.opened.Load() != 0 {
			t.Error("the play left the address")
		}
	})
}

// A jump into a part that is held ends the older requests as well. A look at the
// header or the index doesn't.
func TestFolderFilmJumpsToItsEnds(t *testing.T) {
	const end = farSize - 3<<20
	jump := core.DirectSeekRead{Length: 100 << 20, Span: func(off int64) (int64, int64) { return off, off }}
	for name, tc := range map[string]struct {
		to     int64
		read   core.DirectSeekRead
		reads  int
		goesOn bool
	}{
		"to the start":          {to: 0, read: jump, reads: 1},
		"to the end":            {to: end, read: jump, reads: 1},
		"in small steps":        {to: 0, reads: 3},
		"to the end like this":  {to: end, reads: 3},
		"a look at the header":  {to: 0, reads: 2, goesOn: true},
		"a look at the index":   {to: end, reads: 1, goesOn: true},
		"which another follows": {to: end, reads: 2, goesOn: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newFarService(t, newMemCache())
				r.mib = time.Second
				r.file.Start, r.file.Tail = r.piece(0, 3<<20, nil), r.piece(end, 3<<20, nil)
				src := r.play()
				src.SetPlaybackRate(1 << 20)
				r.plays(src, 500, 2)
				for i := range tc.reads {
					if _, err := src.ReadAtConcurrentContext(core.WithDirectSeekRead(t.Context(), tc.read), make([]byte, 1<<20), tc.to+int64(i)<<20); err != nil {
						t.Fatal(err)
					}
				}
				time.Sleep(10 * time.Millisecond)
				asked, _ := r.requests()
				r.mu.Lock()
				defer r.mu.Unlock()
				if slices.Contains(asked, farRequest{3, 16}) {
					r.open-- // what follows the start is new
				}
				if goesOn := r.open != 0; goesOn != tc.goesOn {
					t.Errorf("%d older requests go on of %v", r.open, asked)
				}
			})
		})
	}
}

// When the start breaks off after the proof, its place is read like any other.
func TestFolderFilmLosesItsStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := newMemCache()
		r := newFarService(t, cache)
		r.file.Start = webfolder.LoadPiece(t.Context(), 0, 3<<20, farSize, func(context.Context) (webfolder.Range, error) {
			body := io.MultiReader(bytes.NewReader(bytes.Repeat([]byte{1}, 100<<10)), breaksOff(time.Second)) // not the service's bytes
			return webfolder.Range{Body: io.NopCloser(body), Length: 3 << 20, Size: farSize}, nil
		})
		if _, err := r.file.Start.Start(t.Context(), 64<<10); err != nil {
			t.Fatal(err)
		}
		src := r.play()
		got := make([]byte, 200<<10)
		if n, err := src.ReadAtContext(t.Context(), got, 0); err != nil || got[0] != 1 || !bytes.Equal(got[100<<10:n], farBytes(100<<10, 100<<10)) {
			t.Errorf("%d bytes, %v", n, err)
		}
		r.plays(src, 0, 4)
		if src.way.left.Load() {
			t.Error("the play left the address")
		}
		_ = src.Close()
		synctest.Wait() // for the writes
		cache.mu.Lock()
		defer cache.mu.Unlock()
		for key := range cache.segs {
			if data := cache.segs[key][8:]; data[0] == 1 && data[1] == 1 {
				t.Errorf("%s has bytes of the start that broke off", key)
			}
		}
	})
}

// breaksOff ends without a byte after a while.
type breaksOff time.Duration

func (w breaksOff) Read([]byte) (int, error) {
	time.Sleep(time.Duration(w))
	return 0, io.ErrUnexpectedEOF
}

// A place goes to the player first, then to reading ahead and the reserve, then to the
// picture that somebody points at and last to what nobody waits for.
func TestFolderPlacesGoInOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newFarService(t, newMemCache())
		src := r.play()
		src.SetPlaybackRate(1 << 20)
		p := src.web.folder
		background, pointed := t.Context(), core.WithPointedPreview(t.Context())
		may := func(when string, back, point bool) {
			t.Helper()
			for ctx, want := range map[context.Context]bool{background: back, pointed: point} {
				leave, ok := p.takeBeside(core.IsPointedPreview(ctx))
				if ok {
					leave()
				}
				if ok != want {
					t.Errorf("%s: pointed at %v, has a place %v", when, core.IsPointedPreview(ctx), ok)
				}
			}
		}
		may("nobody plays", true, true)
		done := p.reads(time.Now)
		may("the player waits", false, false)
		done()
		may("the player has read", false, false)
		time.Sleep(folderIdle)
		may("the player doesn't read", true, true)
		p.reserves.Add(1)
		may("the reserve loads", false, true)
		p.reserves.Add(-1)
		p.pointed.Add(1)
		may("a picture waits", false, true)
		p.pointed.Add(-1)
		leave, _ := p.takeBeside(false)
		may("another one loads", false, false)
		leave()
		r.plays(src, 100, 1)
		time.Sleep(2 * time.Second)
		r.plays(src, 101, 1)
		may("enough is here", true, true)
	})
}

func TestFolderRestGetsLonger(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var r folderRest
		for _, want := range []time.Duration{2, 4, 8, 8} {
			asked := time.Now()
			r.refused(time.Now(), 0)
			r.refused(time.Now(), 0) // another request of the same moment
			if rest := r.over(time.Now()); rest != want*time.Second || !r.careful() {
				t.Errorf("rests %v, want %v s", rest, want)
			}
			r.served(asked) // sent before the refusal
			if !r.careful() {
				t.Error("an old answer ended the caution")
			}
			time.Sleep(want * time.Second)
			if r.over(time.Now()) != 0 {
				t.Error("still at rest")
			}
		}
		r.served(time.Now())
		if r.careful() {
			t.Error("still careful after an answer")
		}
		r.refused(time.Now(), time.Minute)
		if rest := r.over(time.Now()); rest != time.Minute {
			t.Errorf("rests %v, the service said a minute", rest)
		}
	})
}

// A link of the owner's own that gets an empty answer isn't broken either: the
// player waits a moment, and the link stays.
func TestMediaLinkOfABusyServer(t *testing.T) {
	r := newLinkRig(t, "http://link.example/film.mkv", plainServer)
	r.e.now, r.e.limit.now = time.Now, time.Now // the pause has to end
	var asked atomic.Int64
	r.answer = func(w http.ResponseWriter, _ *http.Request) bool {
		if asked.Add(1) != 2 {
			return false
		}
		w.Header().Set("Content-Length", "0")
		return true
	}
	film := r.s
	for _, at := range []int64{0, previewFilmSize / 2} {
		got := make([]byte, 1000)
		if _, err := film.ReadAtContext(t.Context(), got, at); err != nil || !bytes.Equal(got, r.data[at:][:1000]) {
			t.Errorf("at %d: %v", at, err)
		}
	}
	if _, gen, expired := film.f.linkSnapshot(); gen != 0 || expired {
		t.Errorf("the link was renewed: %d, expired %v", gen, expired)
	}
}

func farBytes(from, n int64) []byte {
	p := make([]byte, n)
	_, _ = (&patterned{size: farSize, off: from}).Read(p)
	return p
}

// What was asked for beside the proof is used, wherever a read begins, and wins
// over what the service has there later. A play from the start finds what follows.
func TestFolderFilmUsesItsEnds(t *testing.T) {
	const mib, tail = 1 << 20, farSize - 2<<20
	synctest.Test(t, func(t *testing.T) {
		r := newFarService(t, newMemCache())
		r.file.Start = r.piece(0, mib, nil)
		r.file.Tail = r.piece(tail, 2*mib, func(context.Context) error { time.Sleep(time.Second); return nil })
		src := r.play()
		read := func(at, n int64) (got []byte, took time.Duration, err error) {
			got = make([]byte, n)
			began := time.Now()
			m, err := src.ReadMetadataAtContext(t.Context(), got, at)
			return got[:m], time.Since(began), err
		}
		for _, at := range []int64{farSize, farSize + 5} { // while the end is loading
			if got, took, err := read(at, 100); len(got) != 0 || err != io.EOF || took != 0 {
				t.Errorf("after the end: %d bytes after %v, %v", len(got), took, err)
			}
		}
		if got, took, err := read(mib/2, mib); err != nil || !bytes.Equal(got, farBytes(mib/2, mib)) || took > 330*time.Millisecond {
			t.Errorf("over the end of the first part: %d bytes after %v, %v", len(got), took, err)
		}
		if asked, _ := r.requests(); len(asked) != 1 || asked[0].from != 1 {
			t.Errorf("asked %v", asked)
		}
		r.changed = 0xff // whatever comes from the service now
		time.Sleep(time.Minute)
		other := func(from, n int64) []byte {
			b := farBytes(from, n)
			for i := range b {
				b[i] ^= 0xff
			}
			return b
		}
		for _, tc := range []struct {
			name string
			at   int64
			want []byte
			eof  bool
		}{
			{"the end by itself", tail, farBytes(tail, 100), false},
			{"over the start of the end", tail - 50, append(other(tail-50, 50), farBytes(tail, 50)...), false},
			{"beyond the end", farSize - 50, farBytes(farSize-50, 50), true},
			{"the last byte", farSize - 1, farBytes(farSize-1, 1), true},
		} {
			got, _, err := read(tc.at, 100)
			if !bytes.Equal(got, tc.want) || (err == io.EOF) != tc.eof || err != nil && !tc.eof {
				t.Errorf("%s: %d bytes, %v", tc.name, len(got), err)
			}
		}
		if r.opened.Load() != 0 {
			t.Error("the folder was opened")
		}
	})
	for name, comes := range map[string]int64{"nothing of the end comes": 0, "only a part of it": 70} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newFarService(t, newMemCache())
				r.file.Tail = webfolder.LoadPiece(t.Context(), tail, 2*mib, farSize, func(context.Context) (webfolder.Range, error) {
					time.Sleep(time.Second)
					if comes == 0 {
						return webfolder.Range{}, io.ErrUnexpectedEOF
					}
					return webfolder.Range{Body: io.NopCloser(bytes.NewReader(farBytes(tail, comes))), Length: 2 * mib, Size: farSize}, nil
				})
				src := r.play()
				got := make([]byte, 200)
				if _, err := src.ReadMetadataAtContext(t.Context(), got, tail-50); err != nil || !bytes.Equal(got, farBytes(tail-50, 200)) {
					t.Error(err)
				}
			})
		})
	}
}

// The start and the end of the film that are on their way, thumbnails, what follows
// the start and what is read ahead share the places.
func TestFolderFilmSharesItsPlaces(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newFarService(t, newMemCache())
		started, come := make(chan struct{}), make(chan struct{})
		r.file.Start = r.piece(0, 1<<20, func(context.Context) error { <-started; return nil })
		r.file.Tail = r.piece(farSize-1<<20, 1<<20, func(context.Context) error { <-come; return io.EOF })
		src := r.play()
		s := src.web
		ahead := func(want int) {
			t.Helper()
			if n, rests := s.folderAhead(); n != want || rests {
				t.Errorf("%d requests, want %d; rests %v", n, want, rests)
			}
		}
		place := func(want bool) (leave func()) {
			t.Helper()
			_, leave, ok := s.folderPlace(t.Context())
			if ok != want {
				t.Errorf("a thumbnail may ask: %v", ok)
			}
			return leave
		}
		next := func(want ...farRequest) {
			t.Helper()
			r.requests()
			src.loadNext(1 << 20)
			synctest.Wait()
			if asked, _ := r.requests(); !slices.Equal(asked, want) {
				t.Errorf("for what follows the start the service was asked %v, want %v", asked, want)
			}
		}
		ahead(1) // beside the start and the end
		place(false)
		next()
		close(started)
		synctest.Wait()
		ahead(1) // beside the end
		leave := place(true)
		place(false)
		next()
		leave()
		next(farRequest{1, 16})
		place(false)
		time.Sleep(time.Minute)
		next() // once
		close(come)
		synctest.Wait()
		ahead(2)
		leave = place(true)
		ahead(1)
		leave()
		s.f.folderRest.refused(time.Now(), 0)
		place(false)
		time.Sleep(folderRestFirst)
		ahead(1)
		leave = place(true) // one request, until the service has answered it
		place(false)
		leave()
	})
}

// What came with the comparison isn't used once the owner has changed the address.
func TestFolderFilmDropsItsEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newFarService(t, newMemCache())
		setting, change := context.WithCancel(t.Context())
		r.file.Grant.Until = setting
		r.file.Start = r.piece(0, 1<<20, nil)
		src := r.play()
		change()
		if n, err := src.ReadAtContext(t.Context(), make([]byte, 100), 0); err == nil {
			t.Errorf("%d bytes of the old address", n)
		}
	})
}

// A jump doesn't wait for the rest of the start, and there are still only two requests
// at a time. A read that waits for the start gets it.
func TestFolderFilmJumpEndsItsStart(t *testing.T) {
	for _, waits := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			r := newFarService(t, newMemCache())
			ended := make(chan struct{})
			r.file.Start = r.piece(0, 3<<20, func(ctx context.Context) error {
				defer close(ended)
				return sleep(ctx, 2*time.Second)
			})
			src := r.play()
			read := make(chan error, 1)
			if waits {
				go func() {
					got := make([]byte, 100)
					_, err := src.ReadMetadataAtContext(t.Context(), got, 5)
					if !bytes.Equal(got, farBytes(5, 100)) {
						err = errors.Join(err, errors.New("other bytes"))
					}
					read <- err
				}()
			}
			synctest.Wait()
			r.plays(src, 100, 1)
			select {
			case <-ended:
				if waits {
					t.Error("the start was taken from a read")
				}
			default:
				if !waits {
					t.Error("the start goes on loading")
				}
			}
			if waits {
				if err := <-read; err != nil {
					t.Error(err)
				}
			}
			_ = src.Close()
		})
	}
}

// Everything that reads the film goes through the same door: held bytes are never asked
// for again, and requests belong to the play and end with it.
func TestFolderFilmHasOneDoor(t *testing.T) {
	const mib, tail = 1 << 20, farSize - 2<<20
	window := func() *core.WarmReadWindow { return new(core.WarmReadWindow) }
	for name, read := range map[string]func(*FolderSource, context.Context, []byte, int64) (int, error){
		"play":       (*FolderSource).ReadAtContext,
		"concurrent": (*FolderSource).ReadAtConcurrentContext,
		"metadata":   (*FolderSource).ReadMetadataAtContext,
		"prefetch":   (*FolderSource).ReadAtPrefetchContext,
		"reserve": func(s *FolderSource, ctx context.Context, p []byte, off int64) (int, error) {
			start, next, err := s.PrefetchPlaybackRange(ctx, window(), off, int64(len(p)))
			if err != nil || start != off || next < off+int64(len(p)) {
				return 0, errors.Join(err, fmt.Errorf("from %d to %d", start, next))
			}
			return s.ReadAtPrefetchContext(ctx, p, off)
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newFarService(t, newMemCache())
				r.changed = 0xff // what the service has now
				r.file.Start, r.file.Tail = r.piece(0, 3*mib, nil), r.piece(tail, 2*mib, nil)
				src := r.play()
				for _, at := range []int64{3*mib - 100, tail - 100} {
					got, want := make([]byte, 200), farBytes(at, 200)
					other := want[100:] // after the start
					if at > mib*10 {
						other = want[:100] // before the end
					}
					for i := range other {
						other[i] ^= 0xff
					}
					if n, err := read(src, t.Context(), got, at); n != len(got) || err != nil || !bytes.Equal(got, want) {
						t.Errorf("at %d: %d bytes, %v", at, n, err)
					}
				}
				asked, _ := r.requests()
				for _, a := range asked {
					if a.from < 3 {
						t.Errorf("asked again for the start: %v", asked)
					}
				}
				r.takes = time.Hour
				done := make(chan struct{})
				go func() { defer close(done); _, _ = read(src, t.Context(), make([]byte, 100), 500*mib) }()
				synctest.Wait()
				if len(src.web.folder.runs) == 0 {
					t.Error("the play doesn't know the request")
				}
				_ = src.Close()
				<-done
				if r.open != 0 {
					t.Errorf("%d requests go on after the play", r.open)
				}
				if _, started := src.web.f.startRun(context.Background(), 900, 1, fetchPrefetch, false); started {
					t.Error("a request that belongs to no play")
				}
			})
		})
	}
}

// A line of 10 Mbit/s that delivers steadily keeps the play, for a film of 6 Mbit/s.
func TestFolderFilmStaysOnASlowLine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newFarService(t, newMemCache())
		r.engine.block = 4 << 20 // one takes longer than a read may wait for a byte
		r.mib = 839 * time.Millisecond
		src := r.play()
		began := time.Now()
		r.plays(src, 100, 1)
		if took := time.Since(began); took < folderWait || src.way.left.Load() {
			t.Errorf("after %v left the address: %v", took, src.way.left.Load())
		}
	})
}
