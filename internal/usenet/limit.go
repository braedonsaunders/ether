package usenet

import (
	"context"
	"errors"
	"math/rand/v2"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/logredact"
)

// Server-side connection limits are learned, never configured. A refusal
// (400/502 greeting, or 481/482 naming connections) caps the pool:
//
//   - When the server states its limit N ("connection limit (N)", "max N
//     connections"), the pool never runs above N minus one connection,
//     leaving room for sockets the server is still tearing
//     down. That ceiling only ever goes down for the life of the pool.
//   - When no limit is stated, the pool caps at the peak established
//     count across overlapping dials, and the closed ones the server may
//     still have counted. It widens by one connection per step
//     while requests succeed, until another refusal or the configured count
//     (or ceiling) is reached.
//   - A widened level the server refuses again backs the step off: 5s,
//     10s, 20s, ... up to 5 minutes, so a pool held at its real limit by
//     sustained demand does not spend a refused handshake every few seconds
//     (some providers ban addresses that keep exceeding their limit). The
//     step drops back to 5s once a level holds: more established connections
//     than the refused level complete a command. Time alone does not reset
//     it: a widened level no dial exercised proves nothing, and resetting on
//     it would let the step oscillate instead of growing.
//
// A refusal while the server may still be counting sockets Ether itself
// closed (a cancelled fetch closes its connection) is not a limit: the dial
// is retried after a pause instead. That decision rests on counts, never on
// how long ago anything happened (see teardownRefusalLocked):
//
//   - Every socket the server admitted and that was closed, including one
//     whose handshake failed or was cancelled after the server accepted it,
//     stays a "ghost" the server may still count, until evidence retires it.
//     Another pool on the same account (a replacement after a settings
//     change, or a second provider entry) hands its closed sockets over as
//     ghosts too, and a replacement inherits the ghosts of the pool it
//     replaces.
//   - A refusal is teardown only when the sockets of ours the server could
//     be counting (established, other handshakes in flight, ghosts) reach
//     the size the pool runs at. Below that, our own sockets cannot explain
//     it, so it is a limit, however recently a socket closed.
//   - Our established sockets plus the ghosts still counted never exceed
//     what the server allows, so a dial the server accepts retires every
//     ghost beyond the pool's free slots.
//   - A round is one refusal plus every refusal of a dial that was already
//     in flight when it came back: those dials raced the same teardown and
//     carry no new evidence, however many there were.
//   - Excused rounds form a streak, bounded per pool: once its first round is
//     teardownFor ago, the next refusal is a limit even with ghosts present, so
//     a limit below the pool's size is learned while sockets keep closing.
//     A round leaves the streak once a dial reserved after it is accepted
//     with more of our sockets open than the server had admitted at that
//     refusal (dials that raced the refusal and were accepted count as
//     admitted at it): the server allows more than it refused at, so that
//     refusal was teardown. A dial accepted at or below that level proves
//     nothing (a real limit accepts it too, and a socket closing every
//     round keeps such dials coming), so it doesn't explain the round. The
//     whole streak ends once the pool has accepted
//     as many dials as its size with no refusal in between: demand fell
//     below the refused level and the pool turned over every socket it can
//     hold without a refusal. At a real limit below the size that never
//     happens while demand exceeds it: a dial beyond the limit follows each
//     accepted one. The streak also ends when nothing was refused
//     for teardownFor: what one film met says nothing about a later one.
//   - Every normal dial waits out the pause a refusal sets, half a second by
//     default and never longer: the server may have a place again at any
//     moment, and somebody may wait for it. The dial of a viewer's own read
//     waits only for a refusal of such a dial, not for one of the read-ahead's.
//   - A server that refuses is asked with one dial per pause, whether that one
//     is answered or given up, so that it doesn't see all waiting ones refused
//     each time: some lock an account that is refused often. Once it accepts
//     one, the next follows at once, and then twice as many each time as long
//     as it allows more than it refused at. teardownFor after the last refusal
//     all may dial together again. The breaker's recovery try rests after a
//     refusal too.
//   - An excused refusal is not the provider failing. A read waits it out
//     without spending one of its tries, and it never opens the provider's
//     breaker, even with none of our sockets open. Only a refusal that is
//     not excused counts, and the bounded streak makes sure one comes if the
//     server keeps refusing.
//
// A server that keeps counting a socket Ether closed is, from then on,
// holding the pool below its size: nothing distinguishes that from a lower
// limit except that it outlasts a streak.
//
// A learned unknown limit is unlearned by events too: a dial that succeeds
// with more sockets established than the cap raises the cap to that count,
// and a completed command steps the cap up by one per widen step (paced so a
// provider that bans repeat offenders is not probed in a tight loop).
//
// Failed handshakes pace the next dial on this pool: refusals by a short
// pause (as above), other failures exponentially (until the circuit breaker
// takes over). The pause holds every normal dial that has yet to reserve its
// slot. The breaker's half-open probe waits only after a refusal: once the breaker
// has tripped, its own backoff gates dials, and stacking both would only stretch recovery. The
// breaker alone misses one case this covers: new dials failing while command
// successes on existing connections keep resetting it. Dials are never paced
// before a failure, so parallel cold connections keep first frame fast.
//
// The learned state lives in memory only. A fresh process relearns it with
// a single refusal, while a persisted cap could strand capacity long after
// the owner upgraded the account or another client stopped sharing it.

// limitTiming holds the learning and pacing intervals. Zero fields take the
// defaults below; tests shorten them.
type limitTiming struct {
	widen         time.Duration // one more connection per step after a refusal
	widenMax      time.Duration // longest step after repeated refusals at a level
	teardownGrace time.Duration // hedges and replacement pools leave this long for a closed socket to retire
	refusalPause  time.Duration // dial pause after a refusal
	backoffMin    time.Duration // dial pause after a first failed handshake, doubling
	backoffMax    time.Duration
}

const (
	defaultLimitWiden    = 5 * time.Second
	defaultLimitWidenMax = 5 * time.Minute
	defaultTeardownGrace = 2 * time.Second
	defaultRefusalPause  = 500 * time.Millisecond
	defaultDialBackoff   = 500 * time.Millisecond
	defaultDialBackoffMx = time.Minute
)

func (t *limitTiming) withDefaults() {
	if t.widen <= 0 {
		t.widen = defaultLimitWiden
	}
	if t.widenMax < t.widen {
		t.widenMax = max(defaultLimitWidenMax, t.widen)
	}
	if t.teardownGrace <= 0 {
		t.teardownGrace = defaultTeardownGrace
	}
	if t.refusalPause <= 0 {
		t.refusalPause = defaultRefusalPause
	}
	if t.backoffMin <= 0 {
		t.backoffMin = defaultDialBackoff
	}
	if t.backoffMax < t.backoffMin {
		t.backoffMax = max(defaultDialBackoffMx, t.backoffMin)
	}
}

// connLimit is a pool's learned limit and dial pacing (guarded by pool.mu).
type connLimit struct {
	stated          int       // limit the server stated in a refusal; 0 = never stated
	ceiling         int       // stated minus headroom, only ever lowered; 0 = none
	cap             int       // throttle at what the server carried; 0 = none
	widenAt         time.Time // next one-connection step of cap
	widenStep       time.Duration
	refusedAt       int       // connections the server carried at the last refusal
	probed          bool      // cap widened since the last refusal
	dialing         int       // unfinished dial attempts (counted in pool.live)
	detachedDialing int       // unfinished normal dials detached after caller cancel
	detachedWaiters int       // checkouts waiting for an in-flight detached dial
	dialPeak        int       // peak established sockets across the overlapping attempts
	widenGeneration uint64    // advances whenever a success widens the cap
	dialFails       int       // consecutive failed handshakes (not refusals)
	dialAfter       time.Time // no new handshake starts before this
	viewerDialAfter time.Time // the same for the dial of a viewer's own read, at most dialAfter
	// While the server refuses, asking dials may start before the next pause:
	// one, and twice as many after each that shows it allows more than it
	// refused at. 0 = it does not refuse.
	asking, started int
	lastRefusal     time.Time // see forgetOldRefusalsLocked

	closing         int           // sockets currently executing Close/Quit before TCP teardown completes
	closeWake       chan struct{} // signalled when a socket closes or a handshake slot frees up
	liveDialWaiters int
	authDialing     int
	// Close times within teardownGrace: speculative hedges do not dial into
	// sockets the server may still be tearing down. Admission only; whether
	// a refusal is a limit never depends on them.
	recentCloses []time.Time

	// ghosts are sockets the server admitted and that were closed, which it
	// may still count. See teardownRefusalLocked. closesSeen is the socket
	// budget's close sequence already taken over from other pools.
	// foreignGhosts are those another pool on the account closed.
	ghosts        int
	foreignGhosts int
	closesSeen    uint64
	// refusalRound advances with each refusal judged afresh. A dial records
	// it when reserved; a refusal of a dial reserved in an earlier round
	// raced the refusal that ended that round, and shares its verdict
	// (roundExcused).
	refusalRound uint64
	roundExcused bool
	// counted is how many of this pool's sockets, open and closed, the server
	// may have counted at the refusal that opened the round; 0 once nobody
	// believes any more that it counts the closed ones.
	counted int
	// excused lists the rounds excused as teardown that nothing has
	// explained yet, for at most teardownFor (see dialSucceededLocked).
	// acceptedSinceRefusal counts dials reserved after the last refusal
	// that the server accepted, with no refusal since.
	excused              []excusedRound
	acceptedSinceRefusal int

	// Speculative hedge dial accounting (guarded by pool.mu).
	hedgeReserved  int       // admitted hedges not yet holding or dialing a socket
	activeHedges   int       // hedges currently in flight on this pool
	hedgeDialAfter time.Time // no new hedge dial starts before this
}

// teardownFor is how long a pool excuses refusals in a row as teardown before
// it judges the next one a limit, and how long it keeps them when no other
// follows. Some servers count a closed connection for several seconds.
const teardownFor = 8 * time.Second

// excusedRound is a refusal round excused as teardown: the round, when it was,
// and how many of our sockets the server had admitted at it (dials that raced
// its refusal and were accepted included).
type excusedRound struct {
	round uint64
	at    time.Time
	level int
}

// dialTicket is what a dial records when it is reserved, so its refusal can
// be judged against the state it raced.
type dialTicket struct {
	widenGeneration uint64
	refusalRound    uint64
	viewer          bool // for a viewer's own read
}

// pause holds new handshakes until then, and those for a viewer's own read
// only when viewers is set.
func (l *connLimit) pause(until time.Time, viewers bool) {
	l.dialAfter = later(l.dialAfter, until)
	if viewers {
		l.viewerDialAfter = later(l.viewerDialAfter, until)
	}
}

// pauseRefusedLocked is the pause between two dials while the server refuses.
func (p *pool) pauseRefusedLocked(now time.Time, viewer bool) {
	d := p.o.limits.refusalPause
	p.limit.pause(now.Add(limitJitter(d, d*2)), viewer)
}

// pausedUntil is when a dial at prio may start.
func (l *connLimit) pausedUntil(prio core.Priority) time.Time {
	if prio == core.PriorityLive {
		return l.viewerDialAfter
	}
	return l.dialAfter
}

// connLimitPatterns find a stated connection limit in refusal text.
var connLimitPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)connection\s+limit\s*(?:of|is|=|:)?\s*\(?\s*(\d+)`),
	regexp.MustCompile(`(?i)too\s+many\s+(?:connections|sessions)\s*\(\s*(\d+)\s*\)`),
	regexp.MustCompile(`(?i)max(?:imum)?\s+(?:of\s+)?(\d+)\s+(?:\w+\s+){0,2}(?:connections|sessions)`),
	regexp.MustCompile(`(?i)(?:connections|sessions)\s+(?:limit|max(?:imum)?)\s*(?:of|is|=|:)?\s*\(?\s*(\d+)`),
	regexp.MustCompile(`(?i)limit(?:ed)?\s+(?:of|to)\s+(\d+)\s+(?:\w+\s+){0,2}(?:connections|sessions)`),
	regexp.MustCompile(`(?i)(\d+)\s+(?:\w+\s+){0,2}(?:connections|sessions)\s+(?:allowed|permitted|max(?:imum)?)`),
}

// parseConnLimit returns the connection limit stated in msg, or 0.
func parseConnLimit(msg string) int {
	for _, re := range connLimitPatterns {
		m := re.FindStringSubmatch(msg)
		if m == nil {
			continue
		}
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 && n <= 10_000 {
			return n
		}
	}
	return 0
}

// statedConnLimit extracts a stated limit from a refusal error chain.
func statedConnLimit(err error) int {
	var pe *ProtocolError
	if errors.As(err, &pe) {
		return parseConnLimit(pe.Msg)
	}
	return 0
}

// isIPLimitErr reports a refusal caused by another IP address holding the
// account. Shrinking this pool's socket count cannot clear an IP-sharing lock,
// so the provider must enter connect backoff instead of reporting healthy.
func isIPLimitErr(err error) bool {
	if err == nil {
		return false
	}
	var pe *ProtocolError
	if errors.As(err, &pe) {
		return strings.Contains(strings.ToLower(pe.Msg), "ip address")
	}
	return strings.Contains(strings.ToLower(err.Error()), "ip address")
}

// limitCeiling is the most connections Ether runs against a stated limit.
func limitCeiling(stated int) int {
	return max(1, stated-1)
}

// effectiveLocked is the connection count the semaphore runs at: the target,
// lowered by a learned ceiling and an unknown-limit cap. p.mu must be held.
func (p *pool) effectiveLocked() int {
	n := p.targetLocked()
	if c := p.limit.ceiling; c > 0 {
		n = min(n, c)
	}
	if c := p.limit.cap; c > 0 {
		n = min(n, c)
	}
	return max(n, 1)
}

// limitedLocked reports that the server holds this pool below its target.
func (p *pool) limitedLocked() bool {
	return p.effectiveLocked() < p.targetLocked()
}

// applySize resizes the semaphore to the effective size. resizeMu orders
// concurrent resizes so the last computed size is the one applied.
func (p *pool) applySize() (int, bool) {
	p.resizeMu.Lock()
	defer p.resizeMu.Unlock()
	p.mu.Lock()
	n, fraction := p.effectiveLocked(), p.prefetchFraction
	p.mu.Unlock()
	changed := p.sem.setSize(n, fraction)
	if changed {
		p.sockets.signalBodyCapacity()
		p.sockets.mu.Lock()
		p.sockets.signalLocked()
		p.sockets.mu.Unlock()
	}
	return n, changed
}

// bodyAtConnectionLimit reports whether all slots at a learned or stated
// ceiling are occupied. Use the ceiling even while applySize is catching up.
func (p *pool) bodyAtConnectionLimit() bool {
	p.mu.Lock()
	limited := p.limit.cap > 0 || p.limit.ceiling > 0
	size := p.effectiveLocked()
	p.mu.Unlock()
	return limited && p.sem.stats().InUse >= size
}

// Before a refusal, wait for this provider's dial state to change. Once a
// ceiling is known, a free slot on any provider can affect the route.
func (p *pool) bodyCapacityWake() <-chan struct{} {
	p.mu.Lock()
	if p.limit.cap == 0 && p.limit.ceiling == 0 {
		if p.limit.closeWake == nil {
			p.limit.closeWake = make(chan struct{})
		}
		wake := p.limit.closeWake
		p.mu.Unlock()
		return wake
	}
	p.mu.Unlock()
	return p.sockets.bodyCapacityWake()
}

// noteClose records that Ether closed n of this pool's sockets.
func (p *pool) noteClose(n int) {
	p.mu.Lock()
	p.noteCloseLocked(n)
	p.mu.Unlock()
}

// pruneClosesLocked drops recent close times older than teardownGrace.
// p.mu must be held.
func (p *pool) pruneClosesLocked(now time.Time) {
	l := &p.limit
	grace := p.o.limits.teardownGrace
	cut := 0
	for cut < len(l.recentCloses) && now.Sub(l.recentCloses[cut]) >= grace {
		cut++
	}
	if cut > 0 {
		n := copy(l.recentCloses, l.recentCloses[cut:])
		clear(l.recentCloses[n:])
		l.recentCloses = l.recentCloses[:n]
	}
}

// closingLocked reports how many sockets are still closing (in Quit/Close) or
// were closed within teardownGrace, for hedge admission. p.mu must be held.
func (p *pool) closingLocked(now time.Time) int {
	p.pruneClosesLocked(now)
	return p.limit.closing + len(p.limit.recentCloses)
}

// isTemporaryHedgeCapacityRefusal reports a transient connection-capacity
// refusal on a speculative hedge (excluding simultaneous-IP locks, stated
// connection limits, and general 400/502 service outages).
func isTemporaryHedgeCapacityRefusal(err error, established int) bool {
	return established > 0 && !isIPLimitErr(err) && statedConnLimit(err) == 0 &&
		errors.Is(err, ErrConnectionLimit)
}

// noteCloseLocked is noteClose with p.mu held. Each closed socket becomes a
// ghost the server may still count.
func (p *pool) noteCloseLocked(n int) {
	if n <= 0 {
		return
	}
	now := time.Now()
	p.pruneClosesLocked(now)
	l := &p.limit
	maxEntries := max(p.size*2, 256)
	for range n {
		if len(l.recentCloses) >= maxEntries {
			kept := copy(l.recentCloses, l.recentCloses[1:])
			l.recentCloses = l.recentCloses[:kept]
		}
		l.recentCloses = append(l.recentCloses, now)
	}
	p.addGhostsLocked(n)
}

// addGhostsLocked records n more sockets the server may still count. More
// ghosts than the pool's size cannot change a decision. p.mu must be held.
func (p *pool) addGhostsLocked(n int) {
	p.limit.ghosts = min(p.limit.ghosts+n, max(p.targetLocked(), 1))
}

// retireGhostsLocked keeps at most keep ghosts. p.mu must be held.
func (p *pool) retireGhostsLocked(keep int) {
	p.limit.ghosts = min(p.limit.ghosts, max(keep, 0))
	p.limit.foreignGhosts = min(p.limit.foreignGhosts, p.limit.ghosts)
}

// addForeignGhostsLocked is addGhostsLocked for sockets another pool on the
// account closed. p.mu must be held.
func (p *pool) addForeignGhostsLocked(n int) {
	had := p.limit.ghosts
	p.addGhostsLocked(n)
	p.limit.foreignGhosts += p.limit.ghosts - had
}

// otherPoolSocketsLocked counts sockets other pools hold open on the same
// account (an older pool generation still draining, or another provider
// entry for the account): the server counts them too. Sockets those pools
// closed since the last call become this pool's ghosts. p.mu must be held;
// it is taken before the budget's lock, as in waitSocket.
func (p *pool) otherPoolSocketsLocked() int {
	b := p.sockets
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for owner, count := range b.open {
		if owner.pool != p.key && p.socketOwner.sharesCapacity(owner) {
			n += count
		}
	}
	closed := 0
	for _, c := range b.closed {
		if c.seq > p.limit.closesSeen && c.owner.pool != p.key && p.socketOwner.sharesCapacity(c.owner) {
			closed++
		}
	}
	p.limit.closesSeen = b.closeSeq
	p.addForeignGhostsLocked(closed)
	return n
}

// inheritGhosts gives a pool that replaces others on the same account their
// ghosts: sockets they closed that the server may still count. Sockets they
// close from now on reach p through the socket budget. Call it before p is
// in use.
func (p *pool) inheritGhosts(from ...[]*pool) {
	n := 0
	seen := map[*pool]bool{p: true}
	for _, op := range slices.Concat(from...) {
		if seen[op] || !p.socketOwner.sharesCapacity(op.socketOwner) {
			continue
		}
		seen[op] = true
		op.mu.Lock()
		n += op.limit.ghosts
		op.mu.Unlock()
	}
	p.mu.Lock()
	p.addForeignGhostsLocked(n)
	p.mu.Unlock()
}

// teardownRefusalLocked reports whether a refusal of the dial reserved with
// round is explained by sockets of our own the server may still be counting,
// and spends the excuse. It decides from counts alone:
//
//   - Our sockets the server could be counting: established, other
//     handshakes in flight (this one excluded), sockets still closing, other
//     pools' sockets on the account, and ghosts. If they fall short of the
//     size the pool runs at, a server allowing that size would not have
//     refused: the refusal is evidence of a lower limit.
//   - A refusal of a dial reserved before the last refusal came back is part
//     of that round and shares its verdict: one ghost can refuse every dial
//     in flight at once.
//   - Otherwise the refusal opens a new round. A pool excuses rounds in a row
//     for at most teardownFor, so a limit below its size is learned in a
//     bounded time even while sockets keep closing (a fresh ghost for every
//     round). Rounds leave the streak only on
//     evidence that the server allows more than it refused at (see
//     dialSucceededLocked), and the streak ends when a refusal is judged a
//     limit.
//
// p.mu must be held.
func (p *pool) teardownRefusalLocked(round uint64, now time.Time) bool {
	l := &p.limit
	l.acceptedSinceRefusal = 0
	if round != l.refusalRound {
		return l.roundExcused
	}
	l.refusalRound++
	others := p.otherPoolSocketsLocked()
	// Sockets of ours the server has certainly admitted: established,
	// still closing, and other pools' open sockets on the account.
	held := p.live - l.dialing + l.closing + others
	ours := held + max(l.dialing-1, 0) + l.authDialing + // other handshakes
		l.ghosts
	believed := len(l.excused) == 0 || now.Sub(l.excused[0].at) < teardownFor
	l.roundExcused = l.closing+l.ghosts > 0 && ours >= p.effectiveLocked() && believed
	l.counted = 0
	if believed {
		l.counted = held - others + l.ghosts - l.foreignGhosts
	}
	if !l.roundExcused {
		p.endTeardownStreakLocked()
		return false
	}
	l.excused = append(l.excused, excusedRound{round, now, held})
	return true
}

// forgetOldRefusalsLocked begins anew when nothing was refused for teardownFor:
// that was another time. p.mu must be held.
func (p *pool) forgetOldRefusalsLocked(now time.Time) {
	if l := &p.limit; now.Sub(l.lastRefusal) >= teardownFor {
		l.asking, l.started = 0, 0
		p.endTeardownStreakLocked()
	}
}

// endTeardownStreakLocked forgets the excused rounds. p.mu must be held.
func (p *pool) endTeardownStreakLocked() {
	p.limit.excused = p.limit.excused[:0]
}

// hedgeRefused handles a capacity refusal on a speculative hedge dial. Unlike
// primary dials, a hedge refusal never lowers the learned connection limit or
// trips the breaker; it only pauses further hedge dials briefly.
func (p *pool) hedgeRefused() {
	t := &p.o.limits
	now := time.Now()
	pause := max(t.refusalPause, t.teardownGrace)
	p.mu.Lock()
	p.limit.acceptedSinceRefusal = 0
	p.limit.hedgeDialAfter = later(p.limit.hedgeDialAfter, now.Add(limitJitter(pause, pause*2)))
	p.mu.Unlock()
}

// refusalKind is how refused handled a capacity refusal.
type refusalKind int

const (
	// refusalFailed: not a refusal to wait out (an IP lock); the caller
	// counts it as a failed handshake.
	refusalFailed refusalKind = iota
	// refusalLimit: the account is at its connection limit, now learned.
	refusalLimit
	// refusalTeardown: the server still counts sockets we closed. The
	// caller waits out the pause; it is not a failed try and never
	// reaches the provider's breaker.
	refusalTeardown
)

// refused handles a dial the server turned away as over its connection
// limit. It reports whether the caller should wait for a slot and retry
// (and why) rather than count the provider as failing.
func (p *pool) refused(err error, ticket dialTicket) refusalKind {
	if isIPLimitErr(err) {
		return refusalFailed
	}
	t := &p.o.limits
	now := time.Now()
	stated := statedConnLimit(err)
	widenGeneration := ticket.widenGeneration
	p.mu.Lock()
	p.forgetOldRefusalsLocked(now)
	p.limit.asking, p.limit.started, p.limit.lastRefusal = 1, 0, now
	p.pauseRefusedLocked(now, ticket.viewer)
	// An explicit ceiling remains authoritative during local socket teardown.
	if stated == 0 && p.teardownRefusalLocked(ticket.refusalRound, now) {
		p.mu.Unlock()
		p.teardownRefusals.Add(1)
		if debuggate.Enabled(context.Background(), p.log) {
			p.log.Debug("usenet: connection refused while the server tears down a closed one; retrying", "outcome", logredact.ErrorKind(err))
		}
		return refusalTeardown
	}
	p.limitRefusals.Add(1)
	l := &p.limit
	l.acceptedSinceRefusal = 0
	p.endTeardownStreakLocked()
	live := l.dialPeak
	if stated > 0 {
		c := limitCeiling(stated)
		if p.limit.ceiling == 0 || c < p.limit.ceiling {
			p.limit.ceiling = c
			p.limit.stated = stated
		}
		// A stated limit is authoritative even while other handshakes are
		// in flight. Drop any cap learned from an earlier unknown refusal.
		p.limit.cap = 0
	} else if widenGeneration == l.widenGeneration && (live > 0 || errors.Is(err, ErrConnectionLimit)) {
		// Replies from before a widen do not report on the new level.
		// Within a dial wave the peak cannot drop when a socket closes.
		switch {
		case l.refusedAt == 0 || live > l.refusedAt || l.widenStep == 0:
			// First refusal, or more connections than last time held.
			l.widenStep = t.widen
		case l.probed:
			// The level just widened to was refused again.
			l.widenStep = cappedDouble(l.widenStep, t.widen, t.widenMax)
		}
		// Refusals without a widen in between (a burst of dials hitting
		// the limit together) keep the step.
		l.refusedAt, l.probed = live, false
		l.cap = max(live, l.counted, 1)
		l.widenAt = now.Add(limitJitter(l.widenStep, t.widenMax))
	}
	configured := p.targetLocked()
	p.mu.Unlock()
	if n, changed := p.applySize(); changed {
		p.log.Info("usenet: server allows fewer connections than configured; adapting",
			"configured", configured, "using", n, "server_limit", stated)
	}
	// A capacity response proves the account is full even when every usable
	// socket is still completing its handshake. Scheduling those completions
	// must not turn the same response into a provider/credential failure.
	if live > 0 || errors.Is(err, ErrConnectionLimit) || stated > 0 {
		return refusalLimit
	}
	return refusalFailed
}

// widenLocked steps an unknown-limit cap up by one after a success, at most
// once per widen interval. It reports whether the cap moved; the caller then
// applies the size outside p.mu. p.mu must be held.
func (p *pool) widenLocked(now time.Time) bool {
	if p.limit.cap == 0 || now.Before(p.limit.widenAt) {
		return false
	}
	if p.limit.widenStep == 0 {
		p.limit.widenStep = p.o.limits.widen
	}
	p.limit.cap++
	p.limit.widenGeneration++
	p.limit.probed = true
	p.limit.widenAt = now.Add(limitJitter(p.limit.widenStep, p.o.limits.widenMax))
	top := p.targetLocked()
	if c := p.limit.ceiling; c > 0 {
		top = min(top, c)
	}
	if p.limit.cap >= top {
		p.limit.cap = 0
	}
	return true
}

// heldLocked notes a command completing while the pool has more established
// connections than the server carried at its last refusal: that level holds,
// so widening returns to its shortest step. p.mu must be held.
func (p *pool) heldLocked() {
	l := &p.limit
	if l.refusedAt > 0 && p.live-l.dialing > l.refusedAt {
		l.widenStep = p.o.limits.widen
	}
}

// dialSucceeded records an established socket, clears handshake backoff,
// and raises an unknown-limit cap if more sockets are now open simultaneously.
func (p *pool) dialSucceeded(ticket dialTicket) {
	p.mu.Lock()
	resized := p.dialSucceededLocked(ticket)
	p.mu.Unlock()
	if resized {
		p.applySize()
	}
}

// dialSucceededLocked updates dial accounting with p.mu held and reports
// whether applySize should run after releasing p.mu.
func (p *pool) dialSucceededLocked(ticket dialTicket) bool {
	resized := false
	l := &p.limit
	l.dialing--
	p.signalDialLocked()
	l.dialFails = 0
	est := p.live - l.dialing
	l.dialPeak = max(l.dialPeak, est)
	others := p.otherPoolSocketsLocked()
	// Established sockets plus the ghosts the server still counts never
	// exceed what it allows. At the size the pool runs at, ghosts beyond the
	// free slots are gone. Handshakes still in flight are not certainly
	// counted, so they retire nothing.
	p.retireGhostsLocked(p.effectiveLocked() - est)
	held := est + l.closing + others
	kept := l.excused[:0]
	for _, r := range l.excused {
		switch {
		case ticket.refusalRound <= r.round:
			// This dial raced the round's refusal: the server admitted
			// it at that refusal.
			r.level = max(r.level, held)
		case held > r.level:
			// More of our sockets open at once than the server had
			// admitted at that refusal: it allows more than it refused
			// at, so the refusal was teardown.
			continue
		}
		// At or below the level, this success is what a real limit
		// would allow too: the round stands, and so does its pause.
		kept = append(kept, r)
	}
	l.excused = kept
	// A pool that has accepted as many fresh dials as its size without a
	// refusal has turned over every socket it can hold: whatever refused
	// the rounds before is behind it. At a real limit below the size the
	// dials beyond it keep being refused (every normal dial waits out the
	// pause, then they dial together), so this never ends that streak.
	if ticket.refusalRound == l.refusalRound {
		l.acceptedSinceRefusal++
		if l.acceptedSinceRefusal >= p.effectiveLocked() {
			p.endTeardownStreakLocked()
		}
	}
	if ticket.refusalRound == l.refusalRound {
		// The server had a place: the next dial need not wait.
		l.dialAfter, l.viewerDialAfter = time.Time{}, time.Time{}
		l.started = 0
		if len(l.excused) == 0 {
			l.asking *= 2
		}
		if l.asking >= p.effectiveLocked() {
			l.asking = 0
		}
	}
	if p.limit.cap > 0 {
		if est > p.limit.cap {
			top := p.targetLocked()
			if c := p.limit.ceiling; c > 0 {
				top = min(top, c)
			}
			if est >= top {
				p.limit.cap = 0
			} else {
				p.limit.cap = est
			}
			resized = true
		}
	}
	return resized
}

// dialFailed backs off the next handshake exponentially, with jitter.
func (p *pool) dialFailed() {
	t := &p.o.limits
	p.mu.Lock()
	defer p.mu.Unlock()
	p.limit.dialFails++
	d := t.backoffMin
	for i := 1; i < p.limit.dialFails && d < t.backoffMax; i++ {
		d = cappedDouble(d, t.backoffMin, t.backoffMax)
	}
	d += time.Duration(rand.Float64() * float64(d) / 8)
	p.limit.pause(time.Now().Add(min(d, t.backoffMax)), true)
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// limitJitter spreads capacity retries across clients sharing an account.
func limitJitter(d, cap time.Duration) time.Duration {
	return min(d+time.Duration(rand.Float64()*float64(d)/8), cap)
}
