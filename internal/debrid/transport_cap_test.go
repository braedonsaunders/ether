package debrid

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/safefetch"
)

// Leave each one-byte response open until its caller drains it. With
// no wall clock or real network a parked fifth request is observable.
func TestStreamingTransportWaitsForReuse(t *testing.T) {
	testStreamingTransport(t, "reuse")
}

func TestStreamingTransportLateIdle(t *testing.T) {
	for _, scenario := range []string{"late", "delayed", "restored"} {
		t.Run(scenario, func(t *testing.T) { testStreamingTransport(t, scenario) })
	}
}

func TestStreamingTransportWorkingHost(t *testing.T) {
	testStreamingTransport(t, "working")
}

func TestStreamingTransportReducedCapBesideAnotherHost(t *testing.T) {
	for _, scenario := range []string{"ordinary", "reduced"} {
		t.Run(scenario, func(t *testing.T) { testStreamingTransport(t, scenario) })
	}
}

func testStreamingTransport(t *testing.T, scenario string) {
	synctest.Test(t, func(t *testing.T) {
		const targetHost = "Media.invalid:80"
		addr := dialAddr("http://" + targetHost + "/movie")
		c := newConnCap(defaultHostConnections)
		var dials, sweeps, otherDials atomic.Int32
		transport := func() capTransport {
			tr := newStreamingTransport(c)
			tr.Proxy = nil
			tr.DialContext = c.wrap(func(ctx context.Context, _, target string) (net.Conn, error) {
				if safefetch.OriginalDialAddress(ctx, target) == "other.invalid:80" {
					otherDials.Add(1)
				}
				dials.Add(1)
				client, server := net.Pipe()
				go func() {
					defer server.Close()
					br := bufio.NewReader(server)
					for {
						req, err := http.ReadRequest(br)
						if err != nil {
							return
						}
						req.Body.Close()
						if _, err := io.WriteString(server, "HTTP/1.1 200 OK\r\nContent-Length: 1\r\n\r\nx"); err != nil {
							return
						}
					}
				}()
				return client, nil
			})
			guard := &safefetch.Guard{Dial: tr.DialContext, LookupIP: func(context.Context, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
			}}
			return capTransport{guard.Transport(tr), c}
		}
		primary, hedge := transport(), transport()
		defer primary.CloseIdleConnections()
		defer hedge.CloseIdleConnections()
		c.closeIdle = func() {
			sweeps.Add(1)
			primary.CloseIdleConnections()
			hedge.CloseIdleConnections()
		}
		request := func(ctx context.Context, tr capTransport) (*http.Response, error) {
			r, err := http.NewRequestWithContext(ctx, "GET", "http://"+targetHost+"/movie", nil)
			if err != nil {
				return nil, err
			}
			return tr.RoundTrip(r)
		}
		open := func(tr capTransport) io.ReadCloser {
			t.Helper()
			r, err := request(t.Context(), tr)
			if err != nil {
				t.Fatal(err)
			}
			return r.Body
		}
		drain := func(body io.ReadCloser) {
			t.Helper()
			defer body.Close()
			if n, err := io.Copy(io.Discard, body); err != nil || n != 1 {
				t.Fatalf("read %d: %v", n, err)
			}
		}
		if scenario != "reuse" {
			// A hedge can pass both checks before competing dials fill the
			// transport or a later reset reduces the cap.
			gate := newHostGate(c)
			if !c.hedgeAllowed(addr) {
				t.Fatal("hedge refused before competing dials")
			}
			release, ok := gate.tryAcquire(addr)
			if !ok {
				t.Fatal("no hedge grant")
			}
			defer release()
		}
		if scenario == "working" {
			// Four one-second primary responses at the cap. Each round
			// queues a hedge before the responses end. Read the second
			// host halfway through each round on the hedge transport.
			start := time.Now()
			for range 180 {
				var current []io.ReadCloser
				for range defaultHostConnections {
					current = append(current, open(primary))
				}
				next := make(chan *http.Response, 1)
				go func() {
					req, err := http.NewRequestWithContext(t.Context(), "GET", "http://"+targetHost+"/movie", nil)
					if err != nil {
						next <- nil
						return
					}
					req.Close = true
					r, _ := hedge.RoundTrip(req)
					next <- r
				}()
				synctest.Wait()
				time.Sleep(time.Second / 2)
				req, err := http.NewRequestWithContext(t.Context(), "GET", "http://other.invalid/movie", nil)
				if err != nil {
					t.Fatal(err)
				}
				r, err := hedge.RoundTrip(req)
				if err != nil {
					t.Fatal(err)
				}
				drain(r.Body)
				time.Sleep(time.Second / 2)
				for _, body := range current {
					drain(body)
				}
				r = <-next
				if r == nil {
					t.Fatal("hedge failed")
				}
				drain(r.Body)
				synctest.Wait()
			}
			t.Logf("180 reads, %d connections, %d sweeps in %v", otherDials.Load(), sweeps.Load(), time.Since(start))
			if time.Since(start) != 3*time.Minute {
				t.Error("late hedge")
			}
			return
		}
		if scenario == "ordinary" || scenario == "reduced" {
			held := []io.ReadCloser{open(primary)}
			if scenario == "reduced" {
				c.reduce(addr)
			} else {
				for len(held) < defaultHostConnections {
					held = append(held, open(primary))
				}
			}
			waiting := make(chan *http.Response, 1)
			go func() { r, _ := request(t.Context(), hedge); waiting <- r }()
			synctest.Wait()

			for range 180 {
				req, err := http.NewRequestWithContext(t.Context(), "GET", "http://other.invalid/movie", nil)
				if err != nil {
					t.Fatal(err)
				}
				r, err := primary.RoundTrip(req)
				if err != nil {
					t.Fatal(err)
				}
				drain(r.Body)
				time.Sleep(time.Second)
			}
			other := otherDials.Load()
			t.Logf("180 reads, %d connections, %d sweeps", other, sweeps.Load())
			if other != 1 || sweeps.Load() != 1 {
				t.Error("frequent idle sweeps on unrelated host")
			}
			start := time.Now()
			for _, body := range held {
				drain(body)
			}
			r := <-waiting
			if took := time.Since(start); took > time.Second {
				t.Errorf("hedge waited %v after drain", took)
			}
			if r == nil {
				t.Fatal("hedge failed")
			}
			drain(r.Body)
			return
		}
		var held []io.ReadCloser
		for range defaultHostConnections {
			held = append(held, open(primary))
		}
		if scenario != "reuse" {
			if scenario == "restored" {
				c.reduce(addr)
			}
			// The hedge asks for idle sockets while all are busy. A new
			// primary request then enables keep-alive again before the
			// responses return. No further request will wake the hedge.
			waiting := make(chan *http.Response, 1)
			go func() { r, _ := request(t.Context(), hedge); waiting <- r }()
			synctest.Wait()
			if sweeps.Load() != 1 {
				t.Fatal("hedge did not ask for idle connections")
			}
			if scenario == "restored" {
				time.Sleep(resetCooldown + 100*time.Millisecond)
			}
			if scenario == "delayed" {
				time.Sleep(3800 * time.Millisecond)
			}
			reuse := make(chan *http.Response, 1)
			go func() { r, _ := request(t.Context(), primary); reuse <- r }()
			synctest.Wait()
			for _, body := range held {
				drain(body)
			}
			drain((<-reuse).Body)
			synctest.Wait()
			start := time.Now()
			r := <-waiting
			if r == nil {
				t.Fatal("hedge failed")
			}
			drain(r.Body)
			if took := time.Since(start); took > time.Second {
				t.Errorf("hedge waited %v after primary went idle", took)
			}
			return
		}
		ctx, cancel := context.WithCancel(t.Context())
		result := make(chan error, 1)
		go func() {
			r, err := request(ctx, primary)
			if r != nil {
				r.Body.Close()
			}
			result <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatalf("waiting request: %v", err)
		}
		if sweeps.Load() != 0 {
			t.Fatal("surplus dial asked to drop reusable connections")
		}
		for _, body := range held {
			drain(body)
		}
		synctest.Wait()
		drain(open(primary))
		if dials.Load() != defaultHostConnections {
			t.Fatalf("redial after cancellation: %d", dials.Load())
		}
		// The other transport still has to ask the full pool for space.
		active := open(hedge)
		synctest.Wait()
		if sweeps.Load() != 1 || c.inUse(addr) != 1 {
			t.Fatalf("hedge: sweeps=%d open=%d", sweeps.Load(), c.inUse(addr))
		}
		drain(active)
		// The sweep runs on both transports and may also close the
		// returning hedge. Leave an idle socket for the reduced case.
		drain(open(hedge))
		synctest.Wait()
		if c.inUse(addr) != 1 {
			t.Fatal("expected one idle hedge connection")
		}
		c.reduce(addr)
		active = open(primary)
		synctest.Wait()
		if c.inUse(addr) != 1 {
			t.Fatalf("reduced host: open=%d", c.inUse(addr))
		}
		drain(active)
	})
}

// The limit counts connections. A multiplexed connection can still
// carry more open responses than the HTTP/1 dial budget.
func TestStreamingTransportMultiplexesAtCap(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-release
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	defer close(release)
	c := newConnCap(1)
	tr := newStreamingTransport(c)
	tr.Proxy = nil
	tr.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	tr.DialContext = c.wrap((&net.Dialer{}).DialContext)
	defer tr.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for range 2 {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := tr.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.ProtoMajor != 2 || c.inUse(srv.Listener.Addr().String()) != 1 {
			t.Fatalf("expected one multiplexed connection, got %s and %d sockets", resp.Proto, c.inUse(srv.Listener.Addr().String()))
		}
	}
}
