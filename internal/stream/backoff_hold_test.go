package stream

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/archive/archivetest"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

func TestLiveByteRangeHoldsAcrossProviderBackoffAndKeepsHTTPAlive(t *testing.T) {
	const part = 64 << 10
	want := mkvBytes(41, 8*part)
	srv := nntptest.Start(t, nntptest.Options{Username: "u", Password: "p"})
	postRes, err := srv.Post(map[string][]byte{"video.mkv": want}, part, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}

	var ipLocked atomic.Bool
	refused := make(chan struct{})
	var refusedOnce sync.Once
	srv.SetFault(func(cmd, _ string) nntptest.Fault {
		if cmd == "AUTHINFO" && ipLocked.Load() {
			refusedOnce.Do(func() { close(refused) })
			return nntptest.Fault{Code: 481, Text: "max number of simultaneous IP addresses reached"}
		}
		return nntptest.Fault{}
	})

	fetcher := usenet.New([]config.UsenetProvider{srv.Provider("primary", 4)}, usenet.Options{
		MinIdle:    -1,
		KeepAlive:  -1,
		BackoffMin: 25 * time.Millisecond,
		BackoffMax: 80 * time.Millisecond,
		Retries:    0,
	})
	t.Cleanup(func() { _ = fetcher.Close() })

	e := newTestEngine(t, fetcher, nil, Options{
		ReadAheadMin:      2 * part,
		ReadAheadMax:      4 * part,
		ReadAheadParallel: 2,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	media, err := e.Open(ctx, "backoff-http", postRes.NZB)
	if err != nil {
		t.Fatal(err)
	}
	defer media.Close()

	// Drop the warm socket opened during Open and lock the provider with NNTP 481
	// so both the active HTTP byte-range read and read-ahead hit provider backoff.
	ipLocked.Store(true)
	fetcher.Redial()

	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var start, end int64
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		buf := make([]byte, end-start+1)
		rc := media.(core.ContextReaderAt)
		n, rerr := rc.ReadAtContext(r.Context(), buf, start)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			http.Error(w, rerr.Error(), http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, start+int64(n)-1, media.Size()))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(buf[:n])
	}))
	defer httpSrv.Close()

	rangeStart := int64(2 * part)
	rangeEnd := int64(4*part - 1)
	type httpResult struct {
		status int
		body   []byte
		err    error
	}
	resCh := make(chan httpResult, 1)
	go func() {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, httpSrv.URL+"/stream", nil)
		if err != nil {
			resCh <- httpResult{err: err}
			return
		}
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", rangeStart, rangeEnd))
		resp, err := httpSrv.Client().Do(req)
		if err != nil {
			resCh <- httpResult{err: err}
			return
		}
		defer resp.Body.Close()
		body, rerr := io.ReadAll(resp.Body)
		resCh <- httpResult{status: resp.StatusCode, body: body, err: rerr}
	}()

	select {
	case <-refused:
	case <-ctx.Done():
		t.Fatal("timed out waiting for NNTP 481 refusal")
	}

	// The HTTP range request must still be held open while the provider is in backoff.
	select {
	case r := <-resCh:
		t.Fatalf("HTTP range returned early during backoff: status=%d err=%v", r.status, r.err)
	default:
	}

	ipLocked.Store(false)

	res := <-resCh
	if res.err != nil {
		t.Fatalf("HTTP range request failed: %v", res.err)
	}
	if res.status != http.StatusPartialContent {
		t.Fatalf("HTTP status = %d, want 206 (%s)", res.status, string(res.body))
	}
	if !bytes.Equal(res.body, want[rangeStart:rangeEnd+1]) {
		t.Fatalf("HTTP range payload mismatch: got %d bytes, want %d", len(res.body), rangeEnd-rangeStart+1)
	}

	// Read-ahead failures during backoff must not poison subsequent sequential reads.
	nextBuf := make([]byte, 2*part)
	if n, err := media.ReadAt(nextBuf, rangeEnd+1); err != nil || n != len(nextBuf) || !bytes.Equal(nextBuf, want[rangeEnd+1:rangeEnd+1+int64(len(nextBuf))]) {
		t.Fatalf("follow-up sequential read after backoff recovery: n=%d err=%v", n, err)
	}
}

func TestLiveByteRangeFailsOnlyAfterBackoffHoldBoundExpires(t *testing.T) {
	const part = 64 << 10
	want := mkvBytes(42, 4*part)
	srv := nntptest.Start(t, nntptest.Options{Username: "u", Password: "p"})
	postRes, err := srv.Post(map[string][]byte{"video.mkv": want}, part, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}

	var ipLocked atomic.Bool
	srv.SetFault(func(cmd, _ string) nntptest.Fault {
		if cmd == "AUTHINFO" && ipLocked.Load() {
			return nntptest.Fault{Code: 481, Text: "max number of simultaneous IP addresses reached"}
		}
		return nntptest.Fault{}
	})

	fetcher := usenet.New([]config.UsenetProvider{srv.Provider("primary", 4)}, usenet.Options{
		MinIdle:    -1,
		KeepAlive:  -1,
		BackoffMin: 10 * time.Second,
		BackoffMax: 30 * time.Second,
		Retries:    0,
	})
	t.Cleanup(func() { _ = fetcher.Close() })

	e := newTestEngine(t, fetcher, nil, Options{
		ReadAheadMin: 1,
		ReadAheadMax: 1,
		BackoffHold:  60 * time.Millisecond,
	})
	media, err := e.Open(context.Background(), "backoff-expire", postRes.NZB)
	if err != nil {
		t.Fatal(err)
	}
	defer media.Close()

	ipLocked.Store(true)
	fetcher.Redial()

	_, err = media.(core.ContextReaderAt).ReadAtContext(context.Background(), make([]byte, part), part)
	if !errors.Is(err, usenet.ErrProviderBackoff) || !errors.Is(err, core.ErrSourceUnavailable) {
		t.Fatalf("ReadAtContext after BackoffHold expiry = %v, want ErrProviderBackoff / ErrSourceUnavailable", err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ReadAtContext leaked DeadlineExceeded instead of provider backoff: %v", err)
	}
}

func TestReadAheadBackoffDoesNotPoisonArchiveVerificationOrActiveRead(t *testing.T) {
	const part = 64 << 10
	payload := mkvBytes(43, 2<<20)
	vols := buildRAR(t, []archivetest.RARFile{{Name: "archive.mkv", Data: payload}}, archivetest.RAROptions{
		Version:      5,
		VolumeSize:   256 << 10,
		NewNumbering: true,
	})

	srv := nntptest.Start(t, nntptest.Options{Username: "u", Password: "p"})
	files := make(map[string][]byte, len(vols))
	for i, v := range vols {
		files[fmt.Sprintf("archive.part%02d.rar", i+1)] = v
	}
	postRes, err := srv.Post(files, part, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	nzbBytes, err := nzb.Parse(postRes.NZB)
	if err != nil {
		t.Fatal(err)
	}
	_ = nzbBytes

	var ipLocked atomic.Bool
	srv.SetFault(func(cmd, _ string) nntptest.Fault {
		if cmd == "AUTHINFO" && ipLocked.Load() {
			return nntptest.Fault{Code: 481, Text: "max number of simultaneous IP addresses reached"}
		}
		return nntptest.Fault{}
	})

	fetcher := usenet.New([]config.UsenetProvider{srv.Provider("primary", 4)}, usenet.Options{
		MinIdle:    -1,
		KeepAlive:  -1,
		BackoffMin: 25 * time.Millisecond,
		BackoffMax: 80 * time.Millisecond,
		Retries:    0,
	})
	t.Cleanup(func() { _ = fetcher.Close() })

	e := newTestEngine(t, fetcher, nil, Options{
		ReadAheadMin:      128 << 10,
		ReadAheadMax:      256 << 10,
		ReadAheadParallel: 2,
	})
	src := openMedia(t, e, "rar-backoff", postRes.NZB).(*source)
	if src.plan.isVerified(2) {
		t.Fatal("third RAR volume unexpectedly pre-verified")
	}

	// Force provider into NNTP 481 simultaneous-IP backoff and let read-ahead
	// hit unverified volume 2 while backing off.
	ipLocked.Store(true)
	fetcher.Redial()

	start := src.plan.layout().ext[2].inner
	src.readAhead(start-1, 1)
	src.raWG.Wait()

	// Now start an active client read across volume 2 while still in backoff,
	// then clear the IP lock so the provider recovers.
	got := make([]byte, 128<<10)
	readErr := make(chan error, 1)
	go func() {
		_, err := src.ReadAtContext(context.Background(), got, start)
		readErr <- err
	}()

	ipLocked.Store(false)
	if err := <-readErr; err != nil {
		t.Fatalf("active ReadAtContext into volume 2 after read-ahead backoff failed: %v", err)
	}
	if !bytes.Equal(got, payload[start:start+int64(len(got))]) {
		t.Fatal("RAR payload mismatch after recovering from backoff")
	}
}

func openMedia(t *testing.T, e *Engine, id string, nzbData []byte) core.MediaSource {
	t.Helper()
	m, err := e.Open(context.Background(), id, nzbData)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

// While the line is out no connection can be made. The first read to find out
// meets the failure itself, before the provider is known to rest, and waits too,
// unless the viewer can go on with a copy from elsewhere.
func TestAPlayersReadWaitsWhileNoConnectionCanBeMade(t *testing.T) {
	for _, tc := range []struct {
		name      string
		out       time.Duration
		elsewhere bool
		want      bool
	}{
		{"10 s", 10 * time.Second, false, true},
		{"20 s", 20 * time.Second, false, true},
		{"35 s", 35 * time.Second, false, true},
		{"minutes", 5 * time.Minute, false, false},
		{"a copy elsewhere", 35 * time.Second, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const part = 64 << 10
				want := mkvBytes(41, 8*part)
				srv := nntptest.Start(t, nntptest.Options{Pipe: true})
				posted, err := srv.Post(map[string][]byte{"video.mkv": want}, part, nntptest.PostOptions{})
				if err != nil {
					t.Fatal(err)
				}
				var back time.Time
				fetcher := usenet.New([]config.UsenetProvider{srv.Provider("primary", 4)}, usenet.Options{MinIdle: -1, KeepAlive: -1,
					DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
						if err := quietFor(ctx, time.Until(back)); err != nil {
							return nil, err
						}
						return srv.Dial(ctx, network, addr)
					}})
				defer fetcher.Close()
				e := newTestEngine(t, fetcher, nil, Options{})
				film := openSource(t, e, "film", posted.NZB).(*source)
				back = time.Now().Add(tc.out)
				fetcher.Redial()
				ctx := core.WithUsenetPlaybackDemand(t.Context(), core.UsenetPlaybackDemand{Elsewhere: func() bool { return tc.elsewhere }})
				start := time.Now()
				got := make([]byte, part)
				_, err = film.ReadAtContext(ctx, got, 5*part)
				took := time.Since(start)
				if (err == nil) != tc.want || err == nil && !bytes.Equal(got, want[5*part:6*part]) {
					t.Errorf("the read ended with %v after %v", err, took)
				}
				limit := min(tc.out, DefaultBackoffHold) + 20*time.Second
				if tc.elsewhere {
					limit = usenet.DefaultDialTimeout + time.Second
				}
				if took > limit {
					t.Errorf("the read took %v", took)
				}
			})
		})
	}
}

// However many reads wait, a provider that can't be reached is asked again after
// rests of 1, 2, 4 and then 5 seconds, 13 to 16 times in 45 seconds, also beside one that answers but lacks the article.
func TestWaitingReadsLetAProviderRest(t *testing.T) {
	for _, second := range []bool{false, true} {
		for name, answer := range map[string]func(context.Context) error{
			"refuses at once": func(context.Context) error {
				return &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
			},
			"does not answer": func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() },
		} {
			t.Run(fmt.Sprintf("%s, another provider %v", name, second), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					const part, reads = 64 << 10, 10
					srv := nntptest.Start(t, nntptest.Options{Pipe: true})
					without := nntptest.Start(t, nntptest.Options{Pipe: true})
					posted, err := srv.Post(map[string][]byte{"video.mkv": mkvBytes(41, 40*part)}, part, nntptest.PostOptions{})
					if err != nil {
						t.Fatal(err)
					}
					providers := []config.UsenetProvider{srv.Provider("first", reads)}
					if second {
						providers = append(providers, without.Provider("second", reads))
					}
					var down atomic.Bool
					var dials atomic.Int64
					fetcher := usenet.New(providers, usenet.Options{MinIdle: -1, KeepAlive: -1,
						DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
							if addr == net.JoinHostPort(without.Host(), fmt.Sprint(without.Port())) {
								return without.Dial(ctx, network, addr)
							}
							if down.Load() {
								dials.Add(1)
								return nil, answer(ctx)
							}
							return srv.Dial(ctx, network, addr)
						}})
					defer fetcher.Close()
					e := newTestEngine(t, fetcher, nil, Options{})
					film := openSource(t, e, "film", posted.NZB)
					down.Store(true)
					fetcher.Redial()
					start := time.Now()
					var wg sync.WaitGroup
					for i := range int64(reads) {
						wg.Go(func() {
							if _, err := film.ReadAt(make([]byte, 1000), (3*i+5)*part); err == nil {
								t.Error("a read got an article from nowhere")
							}
						})
					}
					wg.Wait()
					if took, n := time.Since(start), dials.Load(); took < DefaultBackoffHold || n > 2*reads-2 {
						t.Errorf("%d connections tried in %v for %d reads", n, took, reads)
					}
				})
			})
		}
	}
}

func TestAnotherCopySkipsRefusedConnectionRest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const part = 64 << 10
		srv := nntptest.Start(t, nntptest.Options{Pipe: true})
		posted, err := srv.Post(map[string][]byte{"video.mkv": mkvBytes(41, 8*part)}, part, nntptest.PostOptions{})
		if err != nil {
			t.Fatal(err)
		}
		var down atomic.Bool
		var dials atomic.Int64
		fetcher := usenet.New([]config.UsenetProvider{srv.Provider("primary", 4)}, usenet.Options{MinIdle: -1, KeepAlive: -1,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				if down.Load() {
					dials.Add(1)
					return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
				}
				return srv.Dial(ctx, network, addr)
			}})
		defer fetcher.Close()
		e := newTestEngine(t, fetcher, nil, Options{})
		film := openSource(t, e, "film", posted.NZB).(*source)
		down.Store(true)
		fetcher.Redial()
		ctx := core.WithUsenetPlaybackDemand(t.Context(), core.UsenetPlaybackDemand{Elsewhere: func() bool { return true }})
		start := time.Now()
		_, err = film.ReadAtContext(ctx, make([]byte, part), 5*part)
		took := time.Since(start)
		t.Logf("read took %v, %d dials, %v", took, dials.Load(), err)
		if err == nil || dials.Load() == 0 || took >= time.Second {
			t.Fatal("expected refused connection and no wait for the breaker")
		}
	})
}

// Only the first reader can switch to another copy. Keep its first dial
// open until the second reader has joined exactly that segment.
func TestProviderRestFollowsEachReader(t *testing.T) {
	for _, shared := range []bool{true, false} {
		t.Run(fmt.Sprintf("shared=%v", shared), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const part = 64 << 10
				want := mkvBytes(41, 8*part)
				srv := nntptest.Start(t, nntptest.Options{Pipe: true})
				posted, err := srv.Post(map[string][]byte{"video.mkv": want}, part, nntptest.PostOptions{})
				if err != nil {
					t.Fatal(err)
				}
				var down atomic.Bool
				var dials atomic.Int64
				entered, release := make(chan struct{}), make(chan struct{})
				fetcher := usenet.New([]config.UsenetProvider{srv.Provider("primary", 4)}, usenet.Options{MinIdle: -1, KeepAlive: -1,
					DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
						if down.Load() {
							if dials.Add(1) == 1 {
								close(entered)
							}
							select {
							case <-release:
							case <-ctx.Done():
								return nil, ctx.Err()
							}
							return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
						}
						return srv.Dial(ctx, network, addr)
					}})
				defer fetcher.Close()
				e := newTestEngine(t, fetcher, nil, Options{})
				film := openSource(t, e, "film", posted.NZB).(*source)
				down.Store(true)
				fetcher.Redial()
				start := time.Now()
				var alternate atomic.Bool
				alternate.Store(true)
				ctx := core.WithUsenetPlaybackDemand(t.Context(), core.UsenetPlaybackDemand{Elsewhere: alternate.Load})
				first := make(chan error, 1)
				go func() { _, err := film.ReadAtContext(ctx, make([]byte, part), 5*part); first <- err }()
				<-entered
				// Read-ahead may have dialed first. Let the live read register
				// its own article before the other viewer can take ownership.
				synctest.Wait()
				e.mu.Lock()
				live := 0
				for k, fl := range e.flights {
					if k.priority == core.PriorityLive {
						live += fl.liveWaiters
					}
				}
				e.mu.Unlock()
				if live != 1 {
					t.Fatalf("live readers before join: %d", live)
				}
				got := make([]byte, part)
				second := make(chan error, 1)
				read := func(ctx context.Context) { _, err := film.ReadAtContext(ctx, got, 5*part); second <- err }
				if shared {
					before := e.coalesced.Load()
					go read(t.Context())
					synctest.Wait()
					if e.coalesced.Load() == before {
						t.Fatal("second read did not join")
					}
				}
				close(release)
				if err := <-first; err == nil || time.Since(start) >= time.Second {
					t.Fatalf("first reader after %v: %v", time.Since(start), err)
				}
				if !shared {
					// The alternative proved unusable. Return to this same article.
					alternate.Store(false)
					go read(ctx)
				}
				time.AfterFunc(4*time.Second, func() { down.Store(false) })
				err = <-second
				t.Logf("second read after %v, %d failed dials", time.Since(start), dials.Load())
				if err != nil || !bytes.Equal(got, want[5*part:6*part]) || time.Since(start) > DefaultBackoffHold || dials.Load() > 18 {
					t.Fatalf("second reader: %v, %d dials", err, dials.Load())
				}
			})
		})
	}
}

// A second viewer can leave for a different copy during the fetcher's
// short recovery. The original viewer keeps the same requests and budget.
func TestAlternateJoinsRecoveringArticle(t *testing.T) {
	for _, never := range []bool{false, true} {
		var baseline int64
		for _, mode := range []string{"alone", "neither", "second", "late", "both", "after", "during check"} {
			if never && mode == "during check" {
				continue
			}
			run := func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					const part = 64 << 10
					want := mkvBytes(41, 8*part)
					srv := nntptest.Start(t, nntptest.Options{Pipe: true})
					posted, err := srv.Post(map[string][]byte{"video.mkv": want}, part, nntptest.PostOptions{})
					if err != nil {
						t.Fatal(err)
					}
					var down atomic.Bool
					var dials atomic.Int64
					entered, release := make(chan struct{}), make(chan struct{})
					fetcher := usenet.New([]config.UsenetProvider{srv.Provider("primary", 4)}, usenet.Options{MinIdle: -1, KeepAlive: -1, DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
						if down.Load() {
							if dials.Add(1) == 1 {
								close(entered)
							}
							select {
							case <-release:
							case <-ctx.Done():
								return nil, ctx.Err()
							}
							return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
						}
						return srv.Dial(ctx, network, addr)
					}})
					defer fetcher.Close()
					e := newTestEngine(t, fetcher, nil, Options{})
					film := openSource(t, e, "film", posted.NZB).(*source)
					down.Store(true)
					fetcher.Redial()
					start := time.Now()
					checking, releaseCheck := make(chan struct{}, 1), make(chan struct{})
					read := func(other bool) <-chan error {
						done := make(chan error, 1)
						ctx := core.WithUsenetReadAhead(t.Context(), func() bool { return false })
						if other {
							ctx = core.WithUsenetPlaybackDemand(ctx, core.UsenetPlaybackDemand{Elsewhere: func() bool {
								if mode == "during check" {
									select {
									case checking <- struct{}{}:
									default:
									}
									<-releaseCheck
								}
								return true
							}})
						}
						go func() {
							buf := make([]byte, part)
							_, err := film.ReadAtContext(ctx, buf, 5*part)
							if err == nil && !bytes.Equal(buf, want[5*part:6*part]) {
								t.Error("wrong article bytes")
							}
							done <- err
						}()
						return done
					}
					first := read(mode == "both")
					<-entered
					var second <-chan error
					before := e.coalesced.Load()
					if mode != "alone" && mode != "late" && mode != "after" {
						second = read(mode != "neither")
						synctest.Wait()
					}
					if !never {
						time.AfterFunc(time.Second, func() { down.Store(false) })
					}
					close(release)
					if mode == "late" {
						time.Sleep(800 * time.Millisecond)
						second = read(true)
						synctest.Wait()
					}
					if mode == "during check" {
						<-checking
						err := <-first
						close(releaseCheck)
						if err != nil {
							t.Fatal(err)
						}
						if err := <-second; err != nil {
							t.Fatalf("article already arrived: %v", err)
						}
						return
					}
					if second != nil {
						if e.coalesced.Load() == before {
							t.Fatal("article not shared")
						}
						if err := <-second; mode == "neither" {
							if (err != nil) != never {
								t.Fatalf("second: %v", err)
							}
						} else if err == nil || time.Since(start) >= time.Second {
							t.Fatalf("alternate waited %v: %v", time.Since(start), err)
						}
					}
					err = <-first
					if mode == "both" {
						if err == nil || time.Since(start) >= time.Second {
							t.Fatalf("first: %v", err)
						}
						return
					}
					if (err != nil) != never {
						t.Fatalf("opener after %v: %v", time.Since(start), err)
					}
					if mode == "alone" {
						baseline = dials.Load()
					} else if dials.Load() != baseline {
						t.Fatalf("%d failed dials instead of %d", dials.Load(), baseline)
					}
					if !never && mode == "after" {
						if err := <-read(true); err != nil {
							t.Fatalf("reader after recovery: %v", err)
						}
					}
				})
			}
			if mode == "alone" {
				run(t)
			} else {
				t.Run(fmt.Sprintf("never=%t/%s", never, mode), run)
			}
		}
	}
}
