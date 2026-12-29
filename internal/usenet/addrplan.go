package usenet

import (
	"cmp"
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/egress"
)

const (
	addrRefreshTTL        = 5 * time.Minute
	addrRefreshTimeout    = 30 * time.Second // of a lookup nobody waits for
	addrMovedWait         = time.Second      // a failed dial waits this long to hear that the host moved
	addrMaxRaceCandidates = 6
	addrV4HeadStart       = 150 * time.Millisecond
	addrRepinCooldown     = 30 * time.Second
	addrRepinMinSamples   = 4
	addrRepinMinBytes     = 64 << 10
	addrRepinBeatRatio    = 1.25
)

type addrRateStat struct {
	ewmaBps float64
	samples int
}

// addrPlan manages multi-address DNS resolution, family-level (IPv4/IPv6)
// reachability blacklisting, parallel TCP dial racing across up to 6
// resolved IPs, and warm BODY throughput repinning for one provider pool.
type addrPlan struct {
	host        string
	port        int
	lookup      func(ctx context.Context, host string) ([]netip.Addr, error)
	dial        func(ctx context.Context, network, addr string) (net.Conn, error)
	now         func() time.Time
	v4HeadStart time.Duration

	mu          sync.Mutex
	addrs       []netip.Addr
	preferred   netip.Addr
	resolvedAt  time.Time
	refreshing  chan struct{} // closed when the lookup beside the dials ends; nil without one
	v4DeadUntil time.Time
	v6DeadUntil time.Time
	rates       map[netip.Addr]addrRateStat
	lastRepin   time.Time
}

func newAddrPlan(host string, port int, tls bool) *addrPlan {
	if port == 0 {
		port = 119
		if tls {
			port = 563
		}
	}
	return &addrPlan{
		host: host,
		port: port,
		lookup: func(ctx context.Context, h string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", h)
		},
		dial:        egress.TCPDialer(0, 30*time.Second),
		now:         time.Now,
		v4HeadStart: addrV4HeadStart,
		rates:       make(map[netip.Addr]addrRateStat),
	}
}

// candidates returns the addresses to dial, best first. Only a host with no
// known address waits for the name server. Known ones older than addrRefreshTTL
// are used at once and looked up anew beside the dial: a name server that is
// slow or silent must not hold up a login to an address that works.
func (ap *addrPlan) candidates(ctx context.Context, network string) ([]netip.Addr, error) {
	ap.mu.Lock()
	known := len(ap.addrs) > 0
	stale := known && ap.now().Sub(ap.resolvedAt) >= addrRefreshTTL && ap.refreshing == nil
	if stale {
		ap.refreshing = make(chan struct{})
	}
	ap.mu.Unlock()
	switch {
	case !known:
		if err := ap.resolve(ctx); err != nil {
			return nil, err
		}
	case stale:
		go func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), addrRefreshTimeout)
			defer cancel()
			_ = ap.resolve(ctx) // the known ones stay
			ap.mu.Lock()
			close(ap.refreshing)
			ap.refreshing = nil
			ap.mu.Unlock()
		}()
	}

	now := ap.now()
	ap.mu.Lock()
	defer ap.mu.Unlock()
	if len(ap.addrs) == 0 {
		return nil, &net.DNSError{Err: "no addresses found", Name: ap.host, IsNotFound: true}
	}
	var out []netip.Addr
	if network == "tcp4" || network == "tcp6" {
		// An explicit family can retry after the mixed race marked it dead.
		// Select from all DNS records before capping the untried addresses.
		wantV4 := network == "tcp4"
		for _, ip := range ap.addrs {
			if ip.Is4() == wantV4 && (!wantV4 || !wasTriedIPv4(ctx, ip)) {
				out = append(out, ip)
			}
		}
		if len(out) == 0 {
			return nil, &net.DNSError{Err: "no suitable address found", Name: ap.host, IsNotFound: true}
		}
	} else {
		v4OK := now.After(ap.v4DeadUntil)
		v6OK := now.After(ap.v6DeadUntil)
		for _, ip := range ap.addrs {
			if (ip.Is4() && v4OK) || (ip.Is6() && v6OK) {
				out = append(out, ip)
			}
		}
		if len(out) == 0 {
			// Both families marked dead: clear family blacklists and try all.
			ap.v4DeadUntil = time.Time{}
			ap.v6DeadUntil = time.Time{}
			out = slices.Clone(ap.addrs)
		}
	}
	pref := ap.preferred
	rates := ap.rates
	slices.SortStableFunc(out, func(a, b netip.Addr) int {
		if (a == pref) != (b == pref) {
			if a == pref {
				return -1
			}
			return 1
		}
		if a.Is4() != b.Is4() {
			if a.Is4() {
				return -1
			}
			return 1
		}
		return cmp.Compare(rates[b].ewmaBps, rates[a].ewmaBps)
	})
	return selectRaceCandidates(out, addrMaxRaceCandidates), nil
}

// resolve asks for the host's addresses. If that fails, the known ones stay for
// another addrRefreshTTL.
func (ap *addrPlan) resolve(ctx context.Context) error {
	var ips []netip.Addr
	ip, err := netip.ParseAddr(ap.host)
	if err == nil {
		ips = []netip.Addr{ip}
	} else {
		ips, err = ap.lookup(ctx, ap.host)
	}
	var clean []netip.Addr
	for _, ip := range ips {
		if ip = ip.Unmap(); ip.IsValid() && !slices.Contains(clean, ip) {
			clean = append(clean, ip)
		}
	}
	ap.mu.Lock()
	defer ap.mu.Unlock()
	if err == nil && len(clean) > 0 {
		ap.addrs = clean
		if !slices.Contains(clean, ap.preferred) {
			ap.preferred = netip.Addr{}
		}
	}
	ap.resolvedAt = ap.now()
	return err
}

// moved returns the lookup that runs beside a dial of cands, and whether the
// host has none of these addresses any more.
func (ap *addrPlan) moved(cands []netip.Addr) (refreshing <-chan struct{}, moved bool) {
	ap.mu.Lock()
	defer ap.mu.Unlock()
	return ap.refreshing, !slices.ContainsFunc(cands, func(ip netip.Addr) bool { return slices.Contains(ap.addrs, ip) })
}

// selectRaceCandidates caps candidates at limit while ensuring both IPv4 and
// IPv6 families are represented when both are available, so a large set of
// unreachable IPv6 records cannot starve IPv4 out of the dial race.
func selectRaceCandidates(out []netip.Addr, limit int) []netip.Addr {
	if len(out) <= limit {
		return out
	}
	var v4, v6 []netip.Addr
	for _, ip := range out {
		if ip.Is4() {
			v4 = append(v4, ip)
		} else {
			v6 = append(v6, ip)
		}
	}
	if len(v4) == 0 || len(v6) == 0 {
		return out[:limit]
	}
	res := make([]netip.Addr, 0, limit)
	primary, secondary := v4, v6
	if out[0].Is6() {
		primary, secondary = v6, v4
	}
	i, j := 0, 0
	for len(res) < limit && (i < len(primary) || j < len(secondary)) {
		if i < len(primary) {
			res = append(res, primary[i])
			i++
		}
		if len(res) < limit && j < len(secondary) {
			res = append(res, secondary[j])
			j++
		}
	}
	return res
}

// dialContext connects to the provider. When a lookup beside the dial finds that
// the host has moved, it gives up the old addresses and dials the new ones.
func (ap *addrPlan) dialContext(ctx context.Context, network, _ string) (net.Conn, error) {
	cands, err := ap.candidates(ctx, network)
	if err != nil {
		return nil, err
	}
	refreshing, moved := ap.moved(cands)
	if moved { // the lookup was quicker than this
		if cands, err = ap.candidates(ctx, network); err != nil {
			return nil, err
		}
	}
	if refreshing == nil {
		return ap.dialCandidates(ctx, network, cands)
	}
	old, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		conn net.Conn
		err  error
	}
	dialed := make(chan result, 1)
	go func() {
		c, err := ap.dialCandidates(old, network, cands)
		dialed <- result{c, err}
	}()
	var r result
	select {
	case r = <-dialed:
		if r.err != nil {
			wait := time.NewTimer(addrMovedWait)
			defer wait.Stop()
			select {
			case <-refreshing:
			case <-wait.C:
			case <-ctx.Done():
			}
		}
	case <-refreshing:
		if _, moved := ap.moved(cands); moved {
			cancel()
		}
		r = <-dialed
	}
	if _, moved := ap.moved(cands); r.err == nil || !moved || ctx.Err() != nil {
		return r.conn, r.err
	}
	if cands, err = ap.candidates(ctx, network); err != nil {
		return nil, err
	}
	return ap.dialCandidates(ctx, network, cands)
}

// dialCandidates connects to one of cands. When a single candidate exists, it
// dials directly; with multiple candidates, it races up to 6 in parallel,
// returning the first TCP connection to complete and cancelling the losers.
func (ap *addrPlan) dialCandidates(ctx context.Context, network string, cands []netip.Addr) (net.Conn, error) {
	portStr := strconv.Itoa(ap.port)
	if len(cands) == 1 {
		c, derr := ap.dialAddr(ctx, network, cands[0], portStr)
		if derr != nil && !socketAdmissionError(derr) && !errors.Is(ctx.Err(), context.Canceled) {
			ap.noteFamilyFailure(cands)
		}
		return c, derr
	}
	return ap.race(ctx, network, cands, portStr)
}

// dialAddr dials one address and records IPv4 attempts for the Dial that owns
// ctx, so its tcp4 fallback skips them.
func (ap *addrPlan) dialAddr(ctx context.Context, network string, ip netip.Addr, portStr string) (net.Conn, error) {
	noteTriedIPv4(ctx, ip)
	return ap.dial(ctx, network, net.JoinHostPort(ip.String(), portStr))
}

func (ap *addrPlan) race(ctx context.Context, network string, cands []netip.Addr, portStr string) (net.Conn, error) {
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()

	type res struct {
		ip   netip.Addr
		conn net.Conn
		err  error
	}
	ch := make(chan res, len(cands))
	launch := func(ip netip.Addr) {
		go func() {
			c, err := ap.dialAddr(rctx, network, ip, portStr)
			ch <- res{ip: ip, conn: c, err: err}
		}()
	}

	var v4Cands, v6Cands []netip.Addr
	for _, ip := range cands {
		if ip.Is4() {
			v4Cands = append(v4Cands, ip)
		} else {
			v6Cands = append(v6Cands, ip)
		}
	}

	// Happy Eyeballs with IPv4 head-start: when both families are present and
	// we have not explicitly repinned to IPv6, dial IPv4 first and only start
	// IPv6 if IPv4 hasn't connected within v4HeadStart (or all IPv4 dials fail).
	deferV6 := len(v4Cands) > 0 && len(v6Cands) > 0 && ap.v4HeadStart > 0 && !ap.preferredIP().Is6()

	var (
		launched int
		v4Tried  int
		v6Tried  int
	)
	if deferV6 {
		for _, ip := range v4Cands {
			launch(ip)
		}
		launched = len(v4Cands)
		v4Tried = len(v4Cands)
	} else {
		for _, ip := range cands {
			launch(ip)
		}
		launched = len(cands)
		v4Tried = len(v4Cands)
		v6Tried = len(v6Cands)
	}

	var (
		v6Timer *time.Timer
		v6Ch    <-chan time.Time
	)
	if deferV6 {
		v6Timer = time.NewTimer(ap.v4HeadStart)
		defer v6Timer.Stop()
		v6Ch = v6Timer.C
	}
	startV6 := func() {
		if !deferV6 {
			return
		}
		deferV6 = false
		if v6Timer != nil {
			v6Timer.Stop()
		}
		v6Ch = nil
		for _, ip := range v6Cands {
			launch(ip)
		}
		launched += len(v6Cands)
		v6Tried += len(v6Cands)
	}

	var (
		lastErr  error
		v4Fails  int
		v6Fails  int
		v4Done   int
		received int
	)
	for received < launched || deferV6 {
		var r res
		if deferV6 {
			select {
			case r = <-ch:
			case <-v6Ch:
				startV6()
				continue
			case <-ctx.Done():
				cancel()
				go func(rem int) {
					for j := 0; j < rem; j++ {
						late := <-ch
						if late.err == nil && late.conn != nil {
							_ = late.conn.Close()
						}
					}
				}(launched - received)
				return nil, ctx.Err()
			}
		} else {
			r = <-ch
		}
		received++
		if r.err == nil && r.conn != nil {
			cancel()
			go func(rem int) {
				for j := 0; j < rem; j++ {
					late := <-ch
					if late.err == nil && late.conn != nil {
						_ = late.conn.Close()
					}
				}
			}(launched - received)
			ap.mu.Lock()
			if ctx.Err() == nil {
				if v4Tried > 0 && v4Fails == v4Tried {
					ap.v4DeadUntil = ap.now().Add(addrRefreshTTL)
				}
				if v6Tried > 0 && v6Fails == v6Tried {
					ap.v6DeadUntil = ap.now().Add(addrRefreshTTL)
				}
			}
			if !ap.preferred.IsValid() {
				ap.preferred = r.ip
			}
			ap.mu.Unlock()
			return r.conn, nil
		}
		lastErr = r.err
		if r.ip.Is4() {
			v4Done++
			if !socketAdmissionError(r.err) {
				v4Fails++
			}
			if deferV6 && v4Done == v4Tried {
				startV6()
			}
		} else if !socketAdmissionError(r.err) {
			v6Fails++
		}
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return nil, ctx.Err()
	}
	now := ap.now()
	ap.mu.Lock()
	if v4Tried > 0 && v4Fails == v4Tried && v6Tried > 0 {
		ap.v4DeadUntil = now.Add(addrRefreshTTL)
	}
	if v6Tried > 0 && v6Fails == v6Tried && v4Tried > 0 {
		ap.v6DeadUntil = now.Add(addrRefreshTTL)
	}
	ap.mu.Unlock()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, lastErr
}

func (ap *addrPlan) noteFamilyFailure(cands []netip.Addr) {
	now := ap.now()
	ap.mu.Lock()
	defer ap.mu.Unlock()
	if len(ap.addrs) <= 1 {
		return
	}
	allV4, allV6 := true, true
	for _, ip := range cands {
		if ip.Is4() {
			allV6 = false
		} else {
			allV4 = false
		}
	}
	if allV4 {
		ap.v4DeadUntil = now.Add(addrRefreshTTL)
	} else if allV6 {
		ap.v6DeadUntil = now.Add(addrRefreshTTL)
	}
}

// noteBodyRate records a warm BODY transfer rate for ip and reports whether
// ip has sustained >=25% higher throughput than the current preferred IP over
// at least addrRepinMinSamples transfers (with a 30s anti-thrash cooldown).
// When repinned, idle connections on slower IPs can be gently retired as they
// cycle through the pool without interrupting active transfers.
func (ap *addrPlan) noteBodyRate(ip netip.Addr, bytes int64, d time.Duration) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || bytes < addrRepinMinBytes || d <= 0 {
		return false
	}
	bps := float64(bytes) / d.Seconds()
	const alpha = 0.2
	now := ap.now()

	ap.mu.Lock()
	defer ap.mu.Unlock()
	st := ap.rates[ip]
	if st.samples == 0 {
		st.ewmaBps = bps
	} else {
		st.ewmaBps += alpha * (bps - st.ewmaBps)
	}
	st.samples++
	ap.rates[ip] = st

	if !ap.preferred.IsValid() {
		ap.preferred = ip
		return false
	}
	if ip == ap.preferred || st.samples < addrRepinMinSamples || now.Sub(ap.lastRepin) < addrRepinCooldown {
		return false
	}
	prefStat := ap.rates[ap.preferred]
	if prefStat.samples >= addrRepinMinSamples && st.ewmaBps >= prefStat.ewmaBps*addrRepinBeatRatio {
		ap.preferred = ip
		ap.lastRepin = now
		return true
	}
	return false
}

func (ap *addrPlan) preferredIP() netip.Addr {
	ap.mu.Lock()
	defer ap.mu.Unlock()
	return ap.preferred
}
