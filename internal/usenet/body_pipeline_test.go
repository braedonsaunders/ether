package usenet

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
	"github.com/braedonsaunders/ether/internal/yenc"
)

func pipelineReply(tb testing.TB, payload string) string {
	tb.Helper()
	b, err := yenc.EncodeBytes([]byte(payload), yenc.EncodeOptions{Name: "test.bin"})
	if err != nil {
		tb.Fatal(err)
	}
	// Encode includes CRLF but NNTP dot-stuffing is the transport's job.
	lines := strings.Split(string(b), "\r\n")
	for i, line := range lines {
		if strings.HasPrefix(line, ".") {
			lines[i] = "." + line
		}
	}
	// This reply is reused for different commands. Omit the optional ID.
	return "222 0\r\n" + strings.Join(lines, "\r\n") + ".\r\n"
}

// The server refuses to reply until it has read window commands. This catches
// pseudo-pipelining that merely loops over synchronous BodyDecode calls.
func pipelineDial(tb testing.TB, window int, replies []string, observed chan<- []string) func(context.Context, string, string) (net.Conn, error) {
	return pipelineDialGate(tb, window, replies, observed, nil)
}

func pipelineDialGate(tb testing.TB, window int, replies []string, observed chan<- []string, gate <-chan struct{}) func(context.Context, string, string) (net.Conn, error) {
	tb.Helper()
	return func(ctx context.Context, _, _ string) (net.Conn, error) {
		client, server := net.Pipe()
		done := make(chan struct{})
		tb.Cleanup(func() { client.Close(); server.Close(); <-done })
		go func() {
			defer close(done)
			defer server.Close()
			server.SetDeadline(time.Now().Add(3 * time.Second))
			io.WriteString(server, "200 test\r\n")
			r := bufio.NewReader(server)
			lines := make([]string, window)
			for i := range lines {
				line, err := r.ReadString('\n')
				if err != nil {
					return
				}
				lines[i] = strings.TrimSpace(line)
			}
			if observed != nil {
				observed <- lines
			}
			if gate != nil {
				select {
				case <-gate:
				case <-time.After(3 * time.Second):
					return
				}
			}
			for _, reply := range replies {
				if _, err := io.WriteString(server, reply); err != nil {
					return
				}
			}
			// A following STAT proves the previous body framing was completely drained.
			if line, err := r.ReadString('\n'); err == nil && strings.HasPrefix(line, "STAT ") {
				io.WriteString(server, "223 0 "+strings.TrimSpace(strings.TrimPrefix(line, "STAT "))+"\r\n")
			}
		}()
		return client, nil
	}
}

func TestBodyPipelineOrderedIsolatedResponses(t *testing.T) {
	replies := []string{pipelineReply(t, "first"), "430 absent\r\n", "222 0 <bad@test>\r\nnot yenc\r\n.\r\n", pipelineReply(t, "last")}
	wire := make(chan []string, 1)
	c, err := Dial(context.Background(), DialOptions{Host: "test", DialContext: pipelineDial(t, 4, replies, wire)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ids := []string{"first@test", "missing@test", "bad@test", "last@test"}
	var parts []*yenc.Part
	var errs []error
	c.bodyPipeline(context.Background(), ids, nil, func(i int, p *yenc.Part, e error) {
		if i != len(errs) {
			t.Fatalf("out of order %d", i)
		}
		parts = append(parts, p)
		errs = append(errs, e)
	})
	commands := <-wire
	for i, id := range ids {
		if commands[i] != "BODY <"+id+">" {
			t.Fatalf("command %q", commands[i])
		}
	}
	if errs[0] != nil || !errors.Is(errs[1], ErrNoSuchArticle) || !errors.Is(errs[2], ErrCorrupt) || errs[3] != nil {
		t.Fatalf("errors %v", errs)
	}
	if string(parts[0].Data) != "first" || string(parts[3].Data) != "last" {
		t.Fatal("responses crossed")
	}
	if ok, err := c.Stat(context.Background(), "after@test"); !ok || err != nil {
		t.Fatalf("reuse %v %v", ok, err)
	}
}

func TestBodyPipelineIntegratedBoundAndWire(t *testing.T) {
	wire := make(chan []string, 1)
	reply := pipelineReply(t, "payload")
	opts := Options{MinIdle: -1, KeepAlive: -1, BodyPipelineDepth: 4, DialContext: pipelineDial(t, 4, []string{reply, reply, reply, reply}, wire), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	opts.withDefaults()
	p := newPool("test", config.UsenetProvider{Host: "test", Connections: 1}, &opts, opts.Logger, -1, nil)
	defer p.close()
	c, err := p.get(context.Background(), core.PriorityLive)
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 4)
	for i := 0; i < 4; i++ {
		go func(i int) {
			part, _, err := p.body(context.Background(), fmt.Sprintf("%d@test", i), nil, core.PriorityLive, nil)
			if err == nil && string(part.Data) != "payload" {
				err = errors.New("wrong payload")
			}
			results <- err
		}(i)
	}
	// Three queued callers alone can also mean the worker has not claimed
	// its first request and the fourth caller has not registered yet. Wait
	// for all four flights and the claimed request before releasing the socket.
	waitPipeline(t, func() bool {
		p.bodyMu.Lock()
		defer p.bodyMu.Unlock()
		return len(p.bodyFlights) == 4 && p.bodyClaimed[core.PriorityLive] == 1 && len(p.bodyQueue[core.PriorityLive]) == 3
	})
	p.put(c, core.PriorityLive)
	for i := 0; i < 4; i++ {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if got := <-wire; len(got) != 4 {
		t.Fatal(got)
	}
	if st := p.stats(); st.Dials != 1 || st.BODYPipelined != 4 || st.Articles != 4 {
		t.Fatalf("stats %+v", st)
	}
}

func waitPipeline(t *testing.T, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !fn() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for pipeline state")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestBodySingleflightIndependentCancellation(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "shared@test", []byte("payload"))
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	s.SetFault(func(cmd, id string) nntptest.Fault {
		if cmd == "BODY" {
			once.Do(func() { close(entered) })
			<-release
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 2)}, Options{})
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	second := make(chan error, 1)
	go func() { _, err := f.Body(ctx, "shared@test", nil, core.PriorityLive); first <- err }()
	<-entered
	go func() {
		b, err := f.Body(context.Background(), "shared@test", nil, core.PriorityLive)
		if err == nil && string(b) != "payload" {
			err = errors.New("wrong payload")
		}
		second <- err
	}()
	p := f.pools[0]
	waitPipeline(t, func() bool {
		p.bodyMu.Lock()
		defer p.bodyMu.Unlock()
		for _, flight := range p.bodyFlights {
			if flight.waiters == 2 {
				return true
			}
		}
		return false
	})
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	close(release)
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	if got := s.BodyRequests("shared@test"); got != 1 {
		t.Fatalf("downloaded duplicate %d times", got)
	}
}

func TestBodyPipelineCloseInterruptsAndJoins(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "slow@test", []byte("payload"))
	s.SetFault(func(cmd, id string) nntptest.Fault {
		if cmd == "BODY" {
			return nntptest.Fault{BodyDelay: time.Second}
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 1)}, Options{})
	p := f.pools[0]
	done := make(chan error, 1)
	go func() { _, err := f.Body(context.Background(), "slow@test", nil, core.PriorityLive); done <- err }()
	waitPipeline(t, func() bool { return s.BodyRequests("slow@test") == 1 })
	f.Close()
	if err := <-done; err == nil {
		t.Fatal("closed fetch succeeded")
	}
	if st := p.sem.stats(); st.InUse != 0 {
		t.Fatalf("leaked slots %+v", st)
	}
	p.bodyMu.Lock()
	defer p.bodyMu.Unlock()
	if len(p.bodyFlights) != 0 || p.bodyWorkers[0] != 0 {
		t.Fatal("shutdown retained workers/flights")
	}
}

func TestBodyPipelineTransportFailurePoisonsOnlyRemaining(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	for _, id := range []string{"first@test", "broken@test", "last@test"} {
		addSeg(t, s, id, bytes.Repeat([]byte("abc"), 100))
	}
	s.SetFault(func(cmd, id string) nntptest.Fault {
		return nntptest.Fault{Truncate: cmd == "BODY" && id == "broken@test"}
	})
	c := dialServer(t, s)
	var errs []error
	c.bodyPipeline(context.Background(), []string{"first@test", "broken@test", "last@test"}, nil, func(i int, p *yenc.Part, e error) { errs = append(errs, e) })
	if len(errs) != 3 || errs[0] != nil || errs[1] == nil || errs[2] == nil || !c.Broken() {
		t.Fatalf("errors %v broken %v", errs, c.Broken())
	}
}

func TestBreakerSingleRecoveryCommand(t *testing.T) {
	now := time.Unix(1, 0)
	b := newBreaker(time.Second, time.Minute, 1, func() time.Time { return now })
	b.connFailure(io.EOF)
	if _, err := b.admit(); !errors.Is(err, ErrProviderBackoff) {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	id, err := b.admit()
	if id == 0 || err != nil {
		t.Fatalf("probe %v %v", id, err)
	}
	for i := 0; i < 20; i++ {
		if _, err := b.admit(); !errors.Is(err, ErrProviderBackoff) {
			t.Fatal("recovery herd admitted")
		}
	}
	b.releaseProbe(id) // A canceled request must not wedge half-open recovery.
	id, err = b.admit()
	if id == 0 || err != nil {
		t.Fatalf("retry %v %v", id, err)
	}
	b.success()
	b.releaseProbe(id)
	if probe, err := b.admit(); probe != 0 || err != nil {
		t.Fatalf("healthy %v %v", probe, err)
	}
}

func TestBodyPipelineCanceledMemberDoesNotAbortPeers(t *testing.T) {
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	wire := make(chan []string, 1)
	gate := make(chan struct{})
	reply := pipelineReply(t, "payload")
	o := Options{MinIdle: -1, KeepAlive: -1, BodyPipelineDepth: 4, DialContext: pipelineDialGate(t, 3, []string{reply, reply, reply}, wire, gate), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	o.withDefaults()
	p := newPool("test", config.UsenetProvider{Host: "test", Connections: 1}, &o, o.Logger, -1, nil)
	defer p.close()
	c, err := p.get(ctx, core.PriorityLive)
	if err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	defer cancel()
	gone := make(chan error, 1)
	peers := make(chan error, 2)
	go func() { _, _, err := p.body(canceled, "cancel@test", nil, core.PriorityLive, nil); gone <- err }()
	for i := 0; i < 2; i++ {
		go func(i int) {
			part, _, err := p.body(ctx, fmt.Sprintf("peer%d@test", i), nil, core.PriorityLive, nil)
			if err == nil && string(part.Data) != "payload" {
				err = errors.New("wrong peer body")
			}
			peers <- err
		}(i)
	}
	// Two queued requests can also mean only two callers have registered and
	// the worker has not claimed either yet. The fake server requires all
	// three commands in one window, so hold the socket until all callers are
	// registered and the worker has claimed its first request.
	waitPipeline(t, func() bool {
		p.bodyMu.Lock()
		defer p.bodyMu.Unlock()
		return len(p.bodyFlights) == 3 && p.bodyClaimed[core.PriorityLive] == 1 && len(p.bodyQueue[core.PriorityLive]) == 2
	})
	p.put(c, core.PriorityLive)
	select {
	case commands := <-wire: // All three BODY commands are irrevocably on the socket.
		if len(commands) != 3 {
			t.Fatalf("pipeline commands: %v", commands)
		}
	case <-ctx.Done():
		t.Fatal("waiting for pipeline commands:", ctx.Err())
	}
	cancel()
	select {
	case err := <-gone:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("canceled member waited for its body:", ctx.Err())
	}
	close(gate)
	for i := 0; i < 2; i++ {
		select {
		case err := <-peers:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("waiting for peer body:", ctx.Err())
		}
	}
	waitPipeline(t, func() bool { return p.sem.stats().InUse == 0 })
	// If the abandoned member is last, completing both peers can cancel
	// the remaining response instead of wasting bandwidth draining it.
	if st := p.stats(); st.Errors != 0 || st.Articles < 2 || st.Articles > 3 {
		t.Fatalf("healthy peers poisoned %+v", st)
	}
}

func TestBodyPipelineShutdownIncludesReloadedPool(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "slow@test", []byte("payload"))
	s.SetFault(func(cmd, id string) nntptest.Fault {
		if cmd == "BODY" {
			return nntptest.Fault{BodyDelay: time.Second}
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 1)}, Options{})
	old := f.pools[0]
	done := make(chan error, 1)
	go func() { _, err := f.Body(context.Background(), "slow@test", nil, core.PriorityLive); done <- err }()
	waitPipeline(t, func() bool { return s.BodyRequests("slow@test") == 1 })
	f.Update(nil) // Keep the accepted old window graceful until explicit shutdown.
	f.Close()
	if err := <-done; err == nil {
		t.Fatal("shutdown completed stalled old article")
	}
	if old.hasBodyWork() {
		t.Fatal("retired pool retained BODY workers")
	}
}

func TestBodyPipelineTruncatedPredecessorsDoNotExhaustTailRetries(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	const count = 96
	for i := 0; i < count; i++ {
		addSeg(t, s, fmt.Sprintf("part%d@test", i), bytes.Repeat([]byte{byte(i)}, 4096))
	}
	var mu sync.Mutex
	seen := map[string]bool{}
	s.SetFault(func(cmd, id string) nntptest.Fault {
		if cmd != "BODY" {
			return nntptest.Fault{}
		}
		var index int
		fmt.Sscanf(id, "part%d@test", &index)
		mu.Lock()
		first := !seen[id]
		seen[id] = true
		mu.Unlock()
		return nntptest.Fault{Truncate: first && index%7 == 0}
	})
	// FailThreshold high keeps the production circuit breaker out of this
	// test: the injected truncations are the fixture, not the subject, and
	// tripping it (2 consecutive failures, 1s backoff) would abort tail
	// articles with ErrProviderBackoff instead of exercising their retries.
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 4)}, Options{BodyPipelineDepth: 4, FailThreshold: 100})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var next atomic.Int64
	var wg sync.WaitGroup
	errs := make(chan error, count)
	for w := 0; w < 16; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				index := int(next.Add(1) - 1)
				if index >= count {
					return
				}
				data, err := f.Body(ctx, fmt.Sprintf("part%d@test", index), nil, core.PriorityLive)
				if err == nil && !bytes.Equal(data, bytes.Repeat([]byte{byte(index)}, 4096)) {
					err = errors.New("wrong article bytes")
				}
				if err != nil {
					errs <- fmt.Errorf("part%d: %w", index, err)
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestBodyRecoveryPersistentTruncationIsBounded(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "bad@test", bytes.Repeat([]byte("bad"), 4096))
	s.SetFault(func(cmd, id string) nntptest.Fault { return nntptest.Fault{Truncate: cmd == "BODY"} })
	// Three failed sockets establish a transport outage and let us check
	// that recovery spends only its fixed number of passes.
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 1)}, Options{
		FailThreshold: 1, BackoffMin: 20 * time.Millisecond, BackoffMax: 20 * time.Millisecond, Retries: 2,
	})
	_, err := f.Body(context.Background(), "bad@test", nil, core.PriorityLive)
	if err == nil || errors.Is(err, core.ErrArticleMissing) {
		t.Fatalf("wrong error %v", err)
	}
	// Recovery allows eight passes after the initial attempts establish
	// the outage, and it finishes inside the recovery deadline.
	requests := s.BodyRequests("bad@test")
	if requests != minCommandSocketFailures+8 {
		t.Fatalf("recovery request bound: %d", requests)
	}
}

func TestBodyRecoveryCallerCancellation(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "good@test", []byte("good"))
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 1)}, Options{FailThreshold: 1, BackoffMin: 10 * time.Second, BackoffMax: 10 * time.Second})
	f.pools[0].brk.connFailure(io.EOF)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err := f.Body(ctx, "good@test", nil, core.PriorityLive)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cancellation %v", err)
	}
	if requests := s.BodyRequests("good@test"); requests != 0 {
		t.Fatalf("cooldown ignored: %d commands", requests)
	}
}

func TestReadaheadPipelineReservesUrgentLiveSocket(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "urgent@test", []byte("urgent"))
	for i := 0; i < 12; i++ {
		addSeg(t, s, fmt.Sprintf("ahead%d@test", i), []byte("ahead"))
	}
	gate := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(gate) }) }
	entered := make(chan struct{}, 12)
	s.SetFault(func(cmd, id string) nntptest.Fault {
		if cmd == "BODY" && strings.HasPrefix(id, "ahead") {
			entered <- struct{}{}
			<-gate
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 4)}, Options{BodyPipelineDepth: 4})
	defer release()
	p := f.pools[0]
	var held []*Conn
	for i := 0; i < 4; i++ {
		c, err := p.get(context.Background(), core.PriorityLive)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}
	done := make(chan error, 12)
	for i := 0; i < 12; i++ {
		go func(i int) {
			_, err := f.Body(context.Background(), fmt.Sprintf("ahead%d@test", i), nil, core.PriorityReadahead)
			done <- err
		}(i)
	}
	waitPipeline(t, func() bool {
		p.bodyMu.Lock()
		defer p.bodyMu.Unlock()
		return len(p.bodyQueue[core.PriorityReadahead]) == 8
	})
	for _, c := range held {
		p.put(c, core.PriorityLive)
	}
	for i := 0; i < 3; i++ {
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("readahead did not saturate allowed sockets")
		}
	}
	if st := p.stats(); st.ActiveConnections != 3 || st.BODYPipelined != 6 {
		t.Fatalf("expected3 two-deep readahead windows: %+v", st)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	data, err := f.Body(ctx, "urgent@test", nil, core.PriorityLive)
	if err != nil || string(data) != "urgent" {
		t.Fatalf("urgent live blocked behind readahead: %q %v", data, err)
	}
	// Three delayed windows are still blocked: live did not wait for any of them.
	if st := p.stats(); st.ActiveConnections != 3 {
		t.Fatalf("readahead unexpectedly released %+v", st)
	}
	release()
	for i := 0; i < 12; i++ {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
}

func TestMidBodyDropKeepsHealthyIdleSiblings(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "part@test", bytes.Repeat([]byte("data"), 4096))
	var first atomic.Bool
	s.SetFault(func(cmd, id string) nntptest.Fault {
		return nntptest.Fault{Truncate: cmd == "BODY" && first.CompareAndSwap(false, true)}
	})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 4)}, Options{})
	if err := f.Warm(context.Background(), 4); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Body(context.Background(), "part@test", nil, core.PriorityLive); err != nil {
		t.Fatal(err)
	}
	if st := f.Stats()[0]; st.Dials != 4 || st.LiveConnections != 3 {
		t.Fatalf("mid-body failure discarded healthy idle sockets: %+v", st)
	}
}

func TestLiveSharesTransmittedSpeculativeBody(t *testing.T) {
	for _, priority := range []core.Priority{core.PriorityReadahead, core.PriorityPrefetch} {
		t.Run(fmt.Sprint(priority), func(t *testing.T) {
			s := nntptest.Start(t, nntptest.Options{})
			payload := bytes.Repeat([]byte("payload"), 4096)
			addSeg(t, s, "shared@test", payload)
			entered, gate := make(chan struct{}, 1), make(chan struct{})
			var once sync.Once
			release := func() { once.Do(func() { close(gate) }) }
			defer release()
			s.SetFault(func(cmd, id string) nntptest.Fault {
				if cmd == "BODY" {
					entered <- struct{}{}
					<-gate
				}
				return nntptest.Fault{}
			})
			f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 4)}, Options{})
			p := f.pools[0]
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			background := make(chan error, 1)
			live := make(chan error, 1)
			go func() { _, err := f.Body(ctx, "shared@test", nil, priority); background <- err }()
			<-entered
			waitPipeline(t, func() bool {
				p.bodyMu.Lock()
				defer p.bodyMu.Unlock()
				fl := p.bodyFlights[bodyKey{id: "<shared@test>", prio: priority}]
				return fl != nil && fl.started
			})
			go func() {
				data, err := f.Body(context.Background(), "shared@test", nil, core.PriorityLive)
				if err == nil && !bytes.Equal(data, payload) {
					err = errors.New("wrong live payload")
				}
				live <- err
			}()
			waitPipeline(t, func() bool {
				p.bodyMu.Lock()
				defer p.bodyMu.Unlock()
				for _, fl := range p.bodyFlights {
					if fl.liveWaiters == 1 && fl.waiters == 2 {
						return true
					}
				}
				return false
			})
			cancel()
			if err := <-background; !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			release()
			if err := <-live; err != nil {
				t.Fatal(err)
			}
			if n := s.BodyRequests("shared@test"); n != 1 {
				t.Fatalf("active hedge downloaded %d copies", n)
			}
			// Completion publishes the BODY before releasing worker admission.
			// Observe that release rather than racing the worker's cleanup.
			waitPipeline(t, func() bool { return p.bodyAdmission.stats().InUse == 0 })
		})
	}
}

func TestLiveBypassesQueuedSpeculativeBody(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "queued@test", []byte("body"))
	entered, gate := make(chan struct{}, 2), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	defer release()
	s.SetFault(func(cmd, id string) nntptest.Fault {
		if cmd == "BODY" {
			entered <- struct{}{}
			<-gate
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 1)}, Options{})
	p := f.pools[0]
	held, err := p.get(context.Background(), core.PriorityLive)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	background := make(chan error, 1)
	live := make(chan error, 1)
	go func() { _, err := f.Body(ctx, "queued@test", nil, core.PriorityReadahead); background <- err }()
	waitQueued(t, p.sem, core.PriorityReadahead, 1)
	go func() { _, err := f.Body(context.Background(), "queued@test", nil, core.PriorityLive); live <- err }()
	waitQueued(t, p.sem, core.PriorityLive, 1)
	p.put(held, core.PriorityLive)
	<-entered
	waitPipeline(t, func() bool {
		p.bodyMu.Lock()
		defer p.bodyMu.Unlock()
		fl := p.bodyFlights[bodyKey{id: "<queued@test>", prio: core.PriorityLive}]
		return fl != nil && fl.started
	})
	p.bodyMu.Lock()
	speculative := p.bodyFlights[bodyKey{id: "<queued@test>", prio: core.PriorityReadahead}]
	started := speculative != nil && speculative.started
	p.bodyMu.Unlock()
	if started {
		t.Fatal("queued speculative flight jumped ahead of live")
	}
	cancel()
	if err := <-background; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	release()
	if err := <-live; err != nil {
		t.Fatal(err)
	}
	if n := s.BodyRequests("queued@test"); n != 1 {
		t.Fatalf("canceled queued copy reached server %d times", n)
	}
}

func TestCrossPriorityJoinedPayloadsDoNotAlias(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "shared@test", []byte("payload"))
	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	defer release()
	s.SetFault(func(cmd, id string) nntptest.Fault {
		if cmd == "BODY" {
			<-gate
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 2)}, Options{})
	data := make(chan []byte, 2)
	errs := make(chan error, 2)
	go func() {
		b, e := f.Body(context.Background(), "shared@test", nil, core.PriorityReadahead)
		data <- b
		errs <- e
	}()
	p := f.pools[0]
	waitPipeline(t, func() bool {
		p.bodyMu.Lock()
		defer p.bodyMu.Unlock()
		for _, fl := range p.bodyFlights {
			if fl.started {
				return true
			}
		}
		return false
	})
	go func() {
		b, e := f.Body(context.Background(), "shared@test", nil, core.PriorityLive)
		data <- b
		errs <- e
	}()
	waitPipeline(t, func() bool {
		p.bodyMu.Lock()
		defer p.bodyMu.Unlock()
		for _, fl := range p.bodyFlights {
			if fl.liveWaiters == 1 {
				return true
			}
		}
		return false
	})
	release()
	a, b := <-data, <-data
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	a[0] = 'X'
	if string(b) != "payload" {
		t.Fatal("different callers share mutable article bytes")
	}
}

func TestLiveJoinedSpeculativeTailReplaysAtLivePriority(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	for _, id := range []string{"first@test", "other@test", "tail@test"} {
		addSeg(t, s, id, []byte(id))
	}
	firstEntered, otherEntered := make(chan struct{}, 1), make(chan struct{}, 1)
	firstGate, otherGate := make(chan struct{}), make(chan struct{})
	var firstRelease, otherRelease sync.Once
	releaseFirst := func() { firstRelease.Do(func() { close(firstGate) }) }
	defer releaseFirst()
	releaseOther := func() { otherRelease.Do(func() { close(otherGate) }) }
	defer releaseOther()
	var firstSeen atomic.Bool
	s.SetFault(func(cmd, id string) nntptest.Fault {
		if cmd != "BODY" {
			return nntptest.Fault{}
		}
		if id == "first@test" && firstSeen.CompareAndSwap(false, true) {
			firstEntered <- struct{}{}
			<-firstGate
			return nntptest.Fault{Truncate: true}
		}
		if id == "other@test" {
			otherEntered <- struct{}{}
			<-otherGate
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 2)}, Options{BodyPipelineDepth: 4})
	p := f.pools[0]
	held := make([]*Conn, 2)
	for i := range held {
		var err error
		held[i], err = p.get(context.Background(), core.PriorityLive)
		if err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan error, 3)
	request := func(id string) {
		go func() { _, err := f.Body(context.Background(), id, nil, core.PriorityReadahead); done <- err }()
	}
	request("first@test")
	waitQueued(t, p.sem, core.PriorityReadahead, 1)
	request("other@test")
	waitQueued(t, p.sem, core.PriorityReadahead, 2)
	request("tail@test")
	waitPipeline(t, func() bool {
		p.bodyMu.Lock()
		defer p.bodyMu.Unlock()
		return len(p.bodyQueue[core.PriorityReadahead]) == 1
	})
	p.put(held[0], core.PriorityLive)
	<-firstEntered
	waitPipeline(t, func() bool {
		p.bodyMu.Lock()
		defer p.bodyMu.Unlock()
		fl := p.bodyFlights[bodyKey{id: "<tail@test>", prio: core.PriorityReadahead}]
		return fl != nil && fl.started
	})
	live := make(chan error, 1)
	go func() {
		data, err := f.Body(context.Background(), "tail@test", nil, core.PriorityLive)
		if err == nil && string(data) != "tail@test" {
			err = errors.New("wrong tail")
		}
		live <- err
	}()
	waitPipeline(t, func() bool {
		p.bodyMu.Lock()
		defer p.bodyMu.Unlock()
		fl := p.bodyFlights[bodyKey{id: "<tail@test>", prio: core.PriorityReadahead}]
		return fl != nil && fl.liveWaiters == 1
	})
	releaseFirst() // Abort the original two-deep speculative window.
	<-otherEntered // Another speculative socket stays blocked throughout replay.
	waitQueued(t, p.sem, core.PriorityLive, 1)
	p.put(held[1], core.PriorityLive)
	select {
	case err := <-live:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("live tail demoted behind speculative retry")
	}
	releaseOther()
	for i := 0; i < 3; i++ {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	if n := s.BodyRequests("tail@test"); n != 1 {
		t.Fatalf("tail decoded %d times", n)
	}
}

func TestLiveDoesNotJoinSpeculativeGroupNegotiation(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "group@test", []byte("payload"))
	entered, gate := make(chan struct{}, 1), make(chan struct{})
	var first atomic.Bool
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	defer release()
	s.SetFault(func(cmd, id string) nntptest.Fault {
		if cmd == "GROUP" && first.CompareAndSwap(false, true) {
			entered <- struct{}{}
			<-gate
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 2)}, Options{UseGroup: true})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	background := make(chan error, 1)
	go func() {
		_, err := f.Body(ctx, "group@test", []string{"alt.binaries.test"}, core.PriorityReadahead)
		background <- err
	}()
	<-entered
	live, cancelLive := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancelLive()
	data, err := f.Body(live, "group@test", []string{"alt.binaries.test"}, core.PriorityLive)
	if err != nil || string(data) != "payload" {
		t.Fatalf("live inherited speculative GROUP wait: %q %v", data, err)
	}
	cancel()
	release()
	if err := <-background; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

// Direct pool calls isolate the shared transfer's bounds from Fetcher retries.
func TestActiveJoinedStallHonorsDeadlinesAndCancellation(t *testing.T) {
	for _, mode := range []string{"idle", "command", "caller"} {
		t.Run(mode, func(t *testing.T) {
			s := nntptest.Start(t, nntptest.Options{})
			addSeg(t, s, "stalled@test", []byte("payload"))
			s.SetFault(func(cmd, id string) nntptest.Fault {
				if cmd == "BODY" {
					return nntptest.Fault{BodyDelay: 5 * time.Second}
				}
				return nntptest.Fault{}
			})
			o := Options{IdleReadTimeout: 200 * time.Millisecond, CommandTimeout: 3 * time.Second}
			if mode == "command" {
				o.IdleReadTimeout = -1
				o.CommandTimeout = 200 * time.Millisecond
			}
			f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 2)}, o)
			p := f.pools[0]
			background, live := make(chan error, 1), make(chan error, 1)
			go func() {
				_, _, err := p.body(context.Background(), "<stalled@test>", nil, core.PriorityReadahead, nil)
				background <- err
			}()
			key := bodyKey{id: "<stalled@test>", prio: core.PriorityReadahead}
			waitPipeline(t, func() bool {
				p.bodyMu.Lock()
				defer p.bodyMu.Unlock()
				fl := p.bodyFlights[key]
				return fl != nil && fl.started && s.BodyRequests("stalled@test") == 1
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go func() {
				_, _, err := p.body(ctx, "<stalled@test>", nil, core.PriorityLive, nil)
				live <- err
			}()
			waitPipeline(t, func() bool {
				p.bodyMu.Lock()
				defer p.bodyMu.Unlock()
				fl := p.bodyFlights[key]
				return fl != nil && fl.liveWaiters == 1 && fl.waiters == 2
			})
			if mode == "caller" {
				cancel()
				select {
				case err := <-live:
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("joined caller cancellation: %v", err)
					}
				case <-time.After(time.Second):
					t.Fatal("joined caller ignored cancellation")
				}
				p.bodyMu.Lock()
				fl := p.bodyFlights[key]
				retained := fl != nil && fl.waiters == 1 && fl.liveWaiters == 0 && fl.ctx.Err() == nil
				p.bodyMu.Unlock()
				if !retained {
					t.Fatal("canceling live waiter canceled the remaining speculative caller")
				}
			} else {
				select {
				case err := <-live:
					if !isTimeoutError(err) {
						t.Fatalf("joined caller should inherit network timeout: %v", err)
					}
				case <-time.After(time.Second):
					t.Fatal("joined caller exceeded configured network bound")
				}
			}
			select {
			case err := <-background:
				if !isTimeoutError(err) {
					t.Fatalf("original caller should hit network timeout: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("shared stalled transfer ignored network deadlines")
			}
			if n := s.BodyRequests("stalled@test"); n != 1 {
				t.Fatalf("active join sent %d BODY commands", n)
			}
			waitPipeline(t, func() bool { return p.bodyAdmission.stats().InUse == 0 && p.sem.stats().InUse == 0 })
			waitServerActive(t, s, 0)
		})
	}
}

func TestActiveJoinedStallBackfillsBothCallers(t *testing.T) {
	primary := nntptest.Start(t, nntptest.Options{})
	backup := nntptest.Start(t, nntptest.Options{})
	want := []byte("complete healthy backup payload")
	addSeg(t, primary, "stalled@test", want)
	addSeg(t, backup, "stalled@test", want)
	primary.SetFault(func(cmd, id string) nntptest.Fault {
		if cmd == "BODY" {
			return nntptest.Fault{BodyDelay: 5 * time.Second}
		}
		return nntptest.Fault{}
	})
	b := backup.Provider("backup", 2)
	b.Backfill = true
	f := newFetcher(t, []config.UsenetProvider{primary.Provider("primary", 2), b}, Options{
		IdleReadTimeout: 200 * time.Millisecond, CommandTimeout: 3 * time.Second,
	})
	p := f.pools[0]
	done := make(chan error, 2)
	request := func(prio core.Priority) {
		go func() {
			got, err := f.Body(context.Background(), "stalled@test", nil, prio)
			if err == nil && !bytes.Equal(got, want) {
				err = errors.New("backup payload mismatch")
			}
			done <- err
		}()
	}
	request(core.PriorityReadahead)
	key := bodyKey{id: "<stalled@test>", prio: core.PriorityReadahead}
	waitPipeline(t, func() bool {
		p.bodyMu.Lock()
		defer p.bodyMu.Unlock()
		fl := p.bodyFlights[key]
		return fl != nil && fl.started
	})
	request(core.PriorityLive)
	waitPipeline(t, func() bool {
		p.bodyMu.Lock()
		defer p.bodyMu.Unlock()
		fl := p.bodyFlights[key]
		return fl != nil && fl.liveWaiters == 1
	})
	for i := 0; i < 2; i++ {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("shared primary stall prevented backup recovery")
		}
	}
	if n := primary.BodyRequests("stalled@test"); n != 1 {
		t.Fatalf("shared stalled primary attempted %d times", n)
	}
	if n := backup.BodyRequests("stalled@test"); n < 1 || n > 2 {
		t.Fatalf("backup requests: %d", n)
	}
	waitServerActive(t, primary, 0)
}

// A worker that dequeues a flight and gets a socket must not pipeline queued
// flights that sibling workers (started for them, not yet running) will take
// to free connections: that stalls them behind this socket's earlier replies.
// Pipelining resumes once no free slot is left for those siblings. The worker
// that has not dequeued yet is held still by accounting for it without
// starting it, which pins the interleaving that made bursts flaky.
func TestBodyWorkerLeavesQueuedFlightsForPendingSiblings(t *testing.T) {
	for _, tc := range []struct {
		name          string
		holdSlot      bool
		wantBatches   int64
		wantPipelined int64
	}{
		{"free slot", false, 2, 0},
		{"no free slot", true, 1, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := nntptest.Start(t, nntptest.Options{})
			addSeg(t, s, "a@test", []byte("a"))
			addSeg(t, s, "b@test", []byte("b"))
			f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 3)}, Options{KeepAlive: -1, BodyPipelineDepth: 4})
			p := f.pools[0]
			if tc.holdSlot {
				// Connections 3 with two held leaves exactly the slot the
				// worker itself takes.
				c, err := p.get(context.Background(), core.PriorityLive)
				if err != nil {
					t.Fatal(err)
				}
				defer p.put(c, core.PriorityLive)
				c2, err := p.get(context.Background(), core.PriorityLive)
				if err != nil {
					t.Fatal(err)
				}
				defer p.put(c2, core.PriorityLive)
			}
			var flights []*bodyFlight
			p.bodyMu.Lock()
			for _, id := range []string{"a@test", "b@test"} {
				if !p.bodyAdmission.TryAcquire(core.PriorityLive) {
					t.Fatal("admission")
				}
				key := bodyKey{id: id, prio: core.PriorityLive}
				fctx, cancel := context.WithCancelCause(context.Background())
				fl := &bodyFlight{key: key, ctx: fctx, cancel: cancel, done: make(chan struct{}), waiters: 1}
				p.bodyFlights[key] = fl
				p.bodyQueue[core.PriorityLive] = append(p.bodyQueue[core.PriorityLive], fl)
				flights = append(flights, fl)
			}
			p.bodyWorkers[core.PriorityLive] = 2 // one running, one pending
			p.bodyWG.Add(1)
			go p.bodyWorker(core.PriorityLive)
			p.bodyMu.Unlock()
			for _, fl := range flights {
				select {
				case <-fl.done:
				case <-time.After(5 * time.Second):
					t.Fatal("flight did not complete")
				}
				if fl.err != nil {
					t.Fatal(fl.err)
				}
			}
			p.bodyWG.Wait()
			p.bodyMu.Lock()
			p.bodyWorkers[core.PriorityLive]-- // retire the pending sibling
			p.bodyMu.Unlock()
			if st := p.stats(); st.BODYBatches != tc.wantBatches || st.BODYPipelined != tc.wantPipelined {
				t.Fatalf("batches %d pipelined %d, want %d and %d", st.BODYBatches, st.BODYPipelined, tc.wantBatches, tc.wantPipelined)
			}
		})
	}
}

func TestCancelledBodyDrainBudget(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cause    error
		size     int
		reusable bool
	}{
		{"seek", context.Canceled, 64 << 10, true},
		{"hedge", errBodyRaceSettled, 64 << 10, true},
		{"large remainder", context.Canceled, 2 << 20, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, body, _ := strings.Cut(pipelineReply(t, strings.Repeat("a", tc.size)), "\r\n")
			c, err := Dial(context.Background(), DialOptions{
				Host: "test", DialContext: pipelineDial(t, 1, []string{status + "\r\n", body}, nil),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			c.wireConn.onRead = func(int) {
				if c.inBody {
					cancel(tc.cause)
				}
			}
			if tc.cause == errBodyRaceSettled {
				// The independent hedge uses BodyDecode, outside the flight pipeline.
				if _, err := c.BodyDecode(ctx, "article@test", nil); !errors.Is(err, context.Canceled) {
					t.Fatalf("hedge BODY error = %v", err)
				}
			} else {
				c.bodyPipeline(ctx, []string{"article@test"}, nil, func(_ int, _ *yenc.Part, err error) {
					if tc.reusable && err != nil || !tc.reusable && !errors.Is(err, context.Canceled) {
						t.Fatalf("BODY error = %v", err)
					}
				})
			}
			if c.Broken() == tc.reusable {
				t.Fatalf("broken = %v, reusable expected = %v", c.Broken(), tc.reusable)
			}
			if tc.reusable {
				if ok, err := c.Stat(context.Background(), "after@test"); !ok || err != nil {
					t.Fatalf("STAT after drain = %v, %v", ok, err)
				}
			}
		})
	}
}

func TestBodyPipelineRefillsBeforeReadingTail(t *testing.T) {
	dial := func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		done := make(chan struct{})
		t.Cleanup(func() {
			client.Close()
			server.Close()
			<-done
		})
		go func() {
			defer close(done)
			defer server.Close()
			_, _ = io.WriteString(server, "200 ready\r\n")
			r := bufio.NewReader(server)
			for i, want := range []string{"BODY <first@test>\r\n", "BODY <second@test>\r\n", "BODY <third@test>\r\n"} {
				got, err := r.ReadString('\n')
				if err != nil || got != want {
					t.Errorf("command %d = %q, %v, want %q", i, got, err, want)
					return
				}
				// Release the first reply after the initial two commands.
				// The second reply waits for the command that refills its window.
				if i > 0 {
					_, _ = io.WriteString(server, strings.Repeat("430 missing\r\n", i))
				}
			}
		}()
		return client, nil
	}
	c, err := Dial(t.Context(), DialOptions{Host: "test", DialContext: dial})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var delivered, sent int
	c.bodyPipelineStarted(t.Context(), []string{"first@test", "second@test"}, nil, nil, nil, 2, func(outstanding int) (string, func(error)) {
		if sent > 0 {
			return "", nil
		}
		if delivered != 1 || outstanding != 1 {
			t.Errorf("refill after %d replies with %d outstanding", delivered, outstanding)
		}
		return "third@test", func(err error) {
			if err != nil {
				t.Errorf("send refill: %v", err)
			}
			sent++
		}
	}, nil, nil, func(i int, _ *yenc.Part, err error) {
		if i != delivered || !errors.Is(err, ErrNoSuchArticle) {
			t.Errorf("reply %d after %d deliveries = %v", i, delivered, err)
		}
		delivered++
	})
	if delivered != 3 || sent != 1 {
		t.Fatalf("delivered %d replies, sent %d refills", delivered, sent)
	}
}

// closedForWrites is a connection whose peer went away after the first writes: nothing
// more can be sent, but what the peer had answered is still there to read.
type closedForWrites struct {
	net.Conn
	left  atomic.Int32
	cause error
}

func (c *closedForWrites) Write(b []byte) (int, error) {
	if c.left.Add(-1) < 0 {
		return 0, &net.OpError{Op: "write", Net: "tcp", Err: os.NewSyscallError("write", c.cause)}
	}
	return c.Conn.Write(b)
}

// A command that can no longer be sent says nothing about the articles asked for before
// it: their answers count, and only the unsent one is asked for again.
// On a network that is down nobody answers any more: the front fails at once then, and the
// article goes to another provider without waiting for the time limit.
func TestBodyRefillThatCannotBeSentLeavesEarlierReplies(t *testing.T) {
	for _, tc := range []struct {
		cause error
		read  bool
	}{{syscall.ECONNABORTED, true}, {syscall.ECONNRESET, true}, {syscall.EPIPE, true}, {syscall.ENETUNREACH, false}, {syscall.ETIMEDOUT, false}} {
		t.Run(tc.cause.Error(), func(t *testing.T) { testBodyRefillThatCannotBeSent(t, tc.cause, tc.read) })
	}
}

func testBodyRefillThatCannotBeSent(t *testing.T, cause error, read bool) {
	dial := func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		t.Cleanup(func() { client.Close(); server.Close() })
		go func() {
			_, _ = io.WriteString(server, "200 ready\r\n")
			r := bufio.NewReader(server)
			for range 3 {
				if _, err := r.ReadString('\n'); err != nil {
					return
				}
			}
			_, _ = io.WriteString(server, "430 missing\r\n")
			_, _ = io.WriteString(server, "430 missing\r\n430 missing\r\n")
		}()
		c := &closedForWrites{Conn: client, cause: cause}
		c.left.Store(1) // the window of three commands
		return c, nil
	}
	c, err := Dial(t.Context(), DialOptions{Host: "test", DialContext: dial})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var replies []error
	asked := 0
	c.bodyPipelineStarted(t.Context(), []string{"first@test", "second@test", "third@test"}, nil, nil, nil, 3, func(int) (string, func(error)) {
		asked++
		return fmt.Sprintf("refill%d@test", asked), func(err error) {
			if err == nil {
				t.Error("the refill was sent")
			}
		}
	}, nil, nil, func(i int, _ *yenc.Part, err error) {
		if i != len(replies) {
			t.Errorf("reply %d after %d", i, len(replies))
		}
		replies = append(replies, err)
	})
	if len(replies) != 4 || asked != 1 {
		t.Fatalf("%d replies after %d refills: %v", len(replies), asked, replies)
	}
	for i, err := range replies[:3] {
		if (read || i == 0) != errors.Is(err, ErrNoSuchArticle) {
			t.Errorf("article %d got %v, its own answer wanted: %v", i+1, err, read || i == 0)
		}
	}
	if !read && (errors.Is(replies[1], errPipelineUnanswered) || !errors.Is(replies[1], cause)) {
		t.Errorf("the front got %v", replies[1])
	}
	if !errors.Is(replies[3], errPipelineUnanswered) {
		t.Errorf("the refill got %v", replies[3])
	}
	if !c.broken {
		t.Error("the connection would be used again")
	}
}

// The initial flight retains its readahead key after a live-promoted replay.
func TestBodyRefillUsesWorkerPriority(t *testing.T) {
	reply := pipelineReply(t, "payload")
	wire := make(chan []string, 1)
	p, c := refillTestPool(t, pipelineDial(t, 2, []string{reply, reply}, wire))
	initial := refillTestFlight(t, p, "promoted@test", core.PriorityReadahead)
	readahead := refillTestFlight(t, p, "read@test", core.PriorityReadahead)
	live := refillTestFlight(t, p, "live@test", core.PriorityLive)
	p.bodyQueue[core.PriorityReadahead] = []*bodyFlight{readahead}
	p.bodyQueue[core.PriorityLive] = []*bodyFlight{live}
	p.runBodyBatchContext(t.Context(), c, []*bodyFlight{initial}, core.PriorityLive, 2)
	if initial.err != nil || live.err != nil || live.part == nil {
		t.Fatalf("promoted reply = %v, live reply = %v, %v", initial.err, live.part, live.err)
	}
	if got := <-wire; fmt.Sprint(got) != "[BODY <promoted@test> BODY <live@test>]" {
		t.Fatalf("commands = %v", got)
	}
	if q := p.bodyQueue[core.PriorityReadahead]; len(q) != 1 || q[0] != readahead {
		t.Fatal("the live worker consumed the readahead queue")
	}
	p.bodyQueue[core.PriorityReadahead] = nil
	p.completeBody(readahead, nil, context.Canceled)
}

func TestInvalidRefillLeavesPendingBodyIntact(t *testing.T) {
	reply := pipelineReply(t, "payload")
	p, c := refillTestPool(t, pipelineDial(t, 1, []string{reply}, nil))
	initial := refillTestFlight(t, p, "good@test", core.PriorityLive)
	bad := refillTestFlight(t, p, "bad id@test", core.PriorityLive)
	p.bodyQueue[core.PriorityLive] = []*bodyFlight{bad}
	p.runBodyBatchContext(t.Context(), c, []*bodyFlight{initial}, core.PriorityLive, 2)
	if initial.err != nil || initial.part == nil || string(initial.part.Data) != "payload" || c.Broken() {
		t.Fatalf("pending BODY was affected: part = %v, error = %v, broken = %v", initial.part, initial.err, c.Broken())
	}
	if !errors.Is(bad.err, ErrInvalidMessageID) {
		t.Fatalf("invalid refill = %v", bad.err)
	}
}

func refillTestPool(t *testing.T, dial func(context.Context, string, string) (net.Conn, error)) (*pool, *Conn) {
	t.Helper()
	o := Options{MinIdle: -1, KeepAlive: -1, DialContext: dial}
	o.withDefaults()
	p := newPool("test", config.UsenetProvider{Host: "test", Connections: 1}, &o, o.Logger, -1, nil)
	t.Cleanup(p.close)
	c, err := p.get(t.Context(), core.PriorityLive)
	if err != nil {
		t.Fatal(err)
	}
	return p, c
}

func refillTestFlight(t *testing.T, p *pool, id string, prio core.Priority) *bodyFlight {
	t.Helper()
	if !p.bodyAdmission.TryAcquire(prio) {
		t.Fatal("could not reserve BODY admission")
	}
	ctx, cancel := context.WithCancelCause(t.Context())
	f := &bodyFlight{key: bodyKey{id: id, prio: prio}, ctx: ctx, cancel: cancel, done: make(chan struct{}), waiters: 1}
	p.bodyFlights[f.key] = f
	return f
}

func TestCancelledBodySkipsDrainWithLiveWaiter(t *testing.T) {
	status, body, _ := strings.Cut(pipelineReply(t, strings.Repeat("a", 64<<10)), "\r\n")
	p, c := refillTestPool(t, pipelineDial(t, 1, []string{status + "\r\n", body}, nil))
	current := refillTestFlight(t, p, "current@test", core.PriorityLive)
	waiter := refillTestFlight(t, p, "waiting@test", core.PriorityLive)
	// The sole socket is checked out. The next viewer has queued for it.
	p.bodyQueue[core.PriorityLive] = []*bodyFlight{waiter}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c.wireConn.onRead = func(int) {
		if c.inBody {
			cancel()
		}
	}
	c.bodyPipelineStarted(ctx, []string{current.key.id}, nil, nil, nil, 1, nil, nil, p.canDrainBody, func(_ int, _ *yenc.Part, err error) {
		if !errors.Is(err, context.Canceled) {
			t.Errorf("abandoned BODY = %v", err)
		}
	})
	if !c.Broken() {
		t.Fatal("the cancelled BODY held the waiting viewer's socket for a drain")
	}
	p.put(c, core.PriorityLive)
	p.bodyQueue[core.PriorityLive] = nil
	p.completeBody(current, nil, context.Canceled)
	p.completeBody(waiter, nil, context.Canceled)
}

func TestAbandonedBodyWithBufferedTerminatorKeepsSocket(t *testing.T) {
	status, body, _ := strings.Cut(pipelineReply(t, "payload"), "\r\n")
	c, err := Dial(t.Context(), DialOptions{
		Host: "test", DialContext: pipelineDial(t, 1, []string{status + "\r\n", body}, nil),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// The waiter's cancellation and the next viewer's arrival are noticed
	// during the read that also returns the BODY terminator.
	abandoned := false
	c.wireConn.onRead = func(int) {
		if c.inBody {
			if !c.lastBodyReply.IsZero() {
				t.Error("the 222 status recorded completion before the BODY terminator")
			}
			abandoned = true
		}
	}
	part, err := c.bodyDecode(t.Context(), "article@test", nil, func() bool { return abandoned }, func() bool { return false })
	if !abandoned || err != nil || part == nil || string(part.Data) != "payload" || c.Broken() {
		t.Fatalf("abandoned = %v, BODY = %v, %v, broken = %v", abandoned, part, err, c.Broken())
	}
	if c.lastBodyReply.IsZero() {
		t.Fatal("the BODY terminator did not record reply completion")
	}
	if present, err := c.Stat(t.Context(), "next@test"); err != nil || !present {
		t.Fatalf("STAT on the same socket = %v, %v", present, err)
	}
}

func TestBodyReplyMessageID(t *testing.T) {
	payload := strings.Repeat("x", yenc.ProgressStep)
	_, body, _ := strings.Cut(pipelineReply(t, payload), "\r\n")
	for _, tc := range []struct {
		status        string
		wrong, prefix bool
	}{
		// Only an exact echo can publish a prefix.
		{"222 12 <asked@test> body follows", false, true},
		{"222 0 <Asked@TEST>", false, false},
		{"222 0 <other@test> body follows", true, false},
		{"222 123\t<other@test> requested <asked@test>", true, false},
		// No ID in its field. Read the complete article as usual.
		{"222 12 other@test", false, false},
		{"222 <Asked@test>", false, false},
		{"222 0 other@test requested <asked@test>", false, false},
		{"222 0 body follows <cached>", false, false},
		{"222 0 body from news@provider.test", false, false},
		{"222 0 0 <other@test>", false, false},
		{"222 invalid <other@test>", false, false},
		{"222 0 <other@test", false, false},
		{"222 0 <other@test>suffix", false, false},
		{"222 0 <cached>", false, false},
		{"222 0 asked@test", false, false},
		{"222 0 0", false, false},
		{"222 0", false, false},
		{"222 body follows", false, false},
		{"222", false, false},
	} {
		t.Run(tc.status, func(t *testing.T) {
			reply := tc.status + "\r\n" + body
			dial := func(replies ...string) *Conn {
				c, err := Dial(t.Context(), DialOptions{Host: "test", DialContext: pipelineDial(t, len(replies), replies, nil)})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { c.Close() })
				return c
			}
			check := func(path string, c *Conn, part *yenc.Part, err error) {
				t.Helper()
				if tc.wrong {
					if err == nil || isNetworkError(err) || part != nil || !c.Broken() {
						t.Errorf("%s mismatch: error=%v, broken=%v", path, err, c.Broken())
					}
				} else if err != nil || part == nil || string(part.Data) != payload || c.Broken() {
					t.Errorf("%s failed: %v, broken=%v", path, err, c.Broken())
				}
			}
			one := dial(reply)
			part, err := one.BodyDecode(t.Context(), "<asked@test>", nil)
			check("single", one, part, err)

			progressive := dial(reply)
			reported := false
			progressive.bodyPipelineStarted(t.Context(), []string{"asked@test"}, &yenc.DecodeOptions{},
				func(yenc.Header, []byte) { reported = true }, nil, 1, nil, nil, nil,
				func(_ int, p *yenc.Part, err error) { check("progressive", progressive, p, err) })
			if reported != tc.prefix {
				t.Errorf("prefix published = %t, want %t", reported, tc.prefix)
			}

			window := dial(reply, "222 0 <next@test>\r\n"+body)
			var delivered int
			window.bodyPipeline(t.Context(), []string{"asked@test", "next@test"}, nil, func(i int, p *yenc.Part, err error) {
				delivered++
				if i == 0 {
					check("pipeline", window, p, err)
				} else if tc.wrong {
					if p != nil || !errors.Is(err, errPipelineUnanswered) {
						t.Errorf("tail was not left for retry: %v", err)
					}
				} else {
					check("tail", window, p, err)
				}
			})
			if delivered != 2 {
				t.Errorf("delivered %d results", delivered)
			}
		})
	}
}
