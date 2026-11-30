package usenet

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

// Under sustained viewer and background load, changing
// usenet.prefetchSharePercent live never opens more sockets than a
// provider's connection limit (counted by the servers themselves, which
// refuse any connection over it), background prefetch holds no more than
// the new share once the slots it already held are released, a raised share
// admits more background work, and viewers' reads keep being served.
func TestPrefetchShareChangesUnderLoadRespectConnectionLimits(t *testing.T) {
	const (
		latency = 15 * time.Millisecond
		// Slots held above a reduced cap are kept until their article ends.
		grace = 250 * time.Millisecond
		phase = 700 * time.Millisecond
		ids   = 64
	)
	type prov struct {
		s     *nntptest.Server
		p     config.UsenetProvider
		conns int
	}
	var provs []prov
	for i, conns := range []int{8, 6} {
		s := nntptest.Start(t, nntptest.Options{MaxConns: conns, Latency: latency})
		for n := range ids {
			addSeg(t, s, fmt.Sprintf("a%d@x", n), []byte(fmt.Sprintf("article %d", n)))
		}
		p := s.Provider(fmt.Sprintf("p%d", i), conns)
		p.Priority = i
		provs = append(provs, prov{s, p, conns})
	}
	providers := []config.UsenetProvider{provs[0].p, provs[1].p}
	share := func(percent int) config.Usenet {
		return config.Usenet{Providers: providers, MinIdle: -1, PrefetchSharePercent: percent}
	}
	f := newFetcher(t, providers, Options{PrefetchFraction: share(50).PrefetchFraction()})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var (
		wg          sync.WaitGroup
		next        atomic.Int64
		liveDone    atomic.Int64
		prefetchErr atomic.Int64
		liveErr     atomic.Value
	)
	load := func(prio core.Priority) {
		defer wg.Done()
		for ctx.Err() == nil {
			id := fmt.Sprintf("a%d@x", next.Add(1)%ids)
			_, err := f.Body(ctx, id, nil, prio)
			if ctx.Err() != nil {
				return
			}
			switch {
			case err != nil && prio == core.PriorityLive:
				liveErr.Store(err)
			case err != nil:
				prefetchErr.Add(1)
			case prio == core.PriorityLive:
				liveDone.Add(1)
			}
		}
	}
	for range 32 {
		wg.Add(1)
		go load(core.PriorityPrefetch)
	}
	for range 3 {
		wg.Add(1)
		go load(core.PriorityLive)
	}

	type phaseResult struct {
		percent     int
		maxPrefetch []int
		live        int64
	}
	var results []phaseResult
	for _, percent := range []int{50, 25, 90} {
		f.UpdateConfig(share(percent))
		frac := share(percent).PrefetchFraction()
		changed := time.Now()
		res := phaseResult{percent: percent, maxPrefetch: make([]int, len(provs))}
		live0 := liveDone.Load()
		for time.Since(changed) < phase {
			for i, pr := range provs {
				// Actual sockets, as the server counts them.
				if active := pr.s.Stats().Active; active > pr.conns {
					t.Fatalf("share %d%%: provider %d has %d sockets open, limit %d", percent, i, active, pr.conns)
				}
				st := statsFor(f, pr.p.ID)
				if time.Since(changed) < grace {
					continue
				}
				res.maxPrefetch[i] = max(res.maxPrefetch[i], st.PrefetchActive)
				if limit := max(1, int(float64(st.MaxConnections)*frac)); st.PrefetchActive > limit {
					t.Fatalf("share %d%%: provider %d holds %d prefetch slots, cap %d", percent, i, st.PrefetchActive, limit)
				}
			}
			time.Sleep(2 * time.Millisecond)
		}
		res.live = liveDone.Load() - live0
		results = append(results, res)
	}
	// Refusals are counted under load only: canceling the load below drops
	// sockets mid-request, and a redial can reach a server before it has
	// seen the old socket close (a teardown refusal, not a share effect).
	for i, pr := range provs {
		if st := pr.s.Stats(); st.Rejected != 0 {
			t.Fatalf("provider %d refused %d connections under load", i, st.Rejected)
		}
	}
	cancel()
	wg.Wait()

	if err, _ := liveErr.Load().(error); err != nil {
		t.Fatalf("a viewer's read failed: %v", err)
	}
	for i, pr := range provs {
		st := pr.s.Stats()
		if st.MaxActive > pr.conns {
			t.Fatalf("provider %d: %d sockets at most, limit %d", i, st.MaxActive, pr.conns)
		}
	}
	for _, r := range results {
		if r.live == 0 {
			t.Fatalf("share %d%%: no viewer read was served", r.percent)
		}
		t.Logf("share %d%%: max prefetch slots %v, viewer reads %d", r.percent, r.maxPrefetch, r.live)
	}
	// The cap moved both ways: 25% holds the first provider to 2 of 8
	// (checked above), while 90% admits more than 50% did (4 of 8).
	if low, high := results[0].maxPrefetch[0], results[2].maxPrefetch[0]; high <= low {
		t.Fatalf("raising the share to 90%% admitted %d prefetch slots, no more than %d at 50%%", high, low)
	}
}
