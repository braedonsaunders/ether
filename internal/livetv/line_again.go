package livetv

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// A provider notices the end of a stream at its next write, some only after seconds,
// and refuses a new one until then. Whoever starts a channel on a line that has just
// closed asks at these times after its end, and not again: the refusal was about the
// line. An account on which nothing has closed is simply full and gets no such turns.
var askAfterClose = [...]time.Duration{lineNoticed, 2300 * time.Millisecond, 5300 * time.Millisecond}

// lineNoticed is how long the first of them leaves a provider that notices at once.
const lineNoticed = 300 * time.Millisecond

// closedLocked is when a stream of source, on any of its logins, last ended.
func (r *tapRegistry) closedLocked(source string) (at time.Time) {
	for key, p := range r.pace {
		if key == source || strings.HasPrefix(key, source+"/login/") {
			at = maxTime(at, p.closedAt)
		}
	}
	return maxTime(at, r.fromBefore[source])
}

// afterBoot is how long after its own start Ether takes it that a provider still counts
// the streams from before.
const afterBoot = 15 * time.Second

func (r *tapRegistry) noteBoot(at time.Time) {
	r.mu.Lock()
	r.booted = at
	r.mu.Unlock()
}

// oldStreams takes a refusal right after Ether's own start for one by the streams from
// before it: as if they had just ended, once for each account.
func (r *tapRegistry) oldStreams(source string, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if now.Before(r.booted.Add(afterBoot)) && r.closedLocked(source).IsZero() {
		if r.fromBefore == nil {
			r.fromBefore = map[string]time.Time{}
		}
		r.fromBefore[source] = now
	}
}

// nextTurn is when an account is asked next because of its last close, and that close.
func (r *tapRegistry) nextTurn(source string, now time.Time) (at, closed time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	closed = r.closedLocked(source)
	return nextAsk(closed, now), closed
}

func nextAsk(closed, now time.Time) time.Time {
	if !closed.IsZero() {
		for _, after := range askAfterClose {
			if at := closed.Add(after); at.After(now) {
				return at
			}
		}
	}
	return time.Time{}
}

// longestGap is the longest wait between streams a source can be set to.
const longestGap = time.Minute

func (r *tapRegistry) streamEnded(account string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.streamEndedLocked(account, time.Now())
}

// streamEndedLocked notes that a stream the provider counted has ended. What Ether fetches
// ahead or keeps ready beside a stream is none.
func (r *tapRegistry) streamEndedLocked(account string, now time.Time) {
	p := r.sourcePaceLocked(account)
	p.ends = append(slices.DeleteFunc(p.ends, func(end time.Time) bool { return now.Sub(end) >= longestGap }), now)
}

// noteDelivered notes that the provider delivers on an input: it counts that as a stream,
// and a while after its end perhaps still.
func (r *tapRegistry) noteDelivered(ref providerInputRef) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.inputs[ref.source][ref.key] == 0 {
		return
	}
	if r.delivered == nil {
		r.delivered = map[providerInputRef]bool{}
	}
	r.delivered[ref] = true
}

// freeAt is when a line of an account is free for a new stream, by the ends of earlier ones
// (oldest first): now while the lines in use and those ended less than gap ago leave one of
// limit free, and otherwise gap after the end of the one whose line it takes. Where nobody
// says how many lines there are, the last end counts.
func freeAt(ends []time.Time, limit, others int, gap time.Duration, now time.Time) time.Time {
	for len(ends) > 0 && !ends[0].Add(gap).After(now) {
		ends = ends[1:]
	}
	free := 0
	if limit > 0 {
		free = max(limit-others-1, 0)
	}
	if gap <= 0 || len(ends) <= free {
		return now
	}
	return ends[len(ends)-free-1].Add(gap)
}

// newStreamAt is when the provider may be asked for the stream of g, which holds its line
// already. With a free line nobody waits.
func (s *Service) newStreamAt(g *inputGrant, e authEntry, now time.Time) time.Time {
	if l := g.login; l != nil {
		p := &s.loginPool
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.freeAtLocked(l.source, l.accountID, l, l.limit, e.gap, now)
	}
	r := &s.inputRelay.taps
	r.mu.Lock()
	defer r.mu.Unlock()
	others := r.inUseLocked(g.source)
	if g.releaseSlot != nil {
		others--
	}
	var ends []time.Time
	if p := r.pace[g.source]; p != nil {
		ends = p.ends
	}
	return freeAt(ends, e.limit, others, e.gap, now)
}

// noteEndLocked notes that a stream of a sign-in has ended.
func (p *loginPool) noteEndLocked(account string, now time.Time) {
	if p.ended == nil {
		p.ended = map[string]time.Time{}
	}
	if last := p.ended[account]; !last.IsZero() {
		if p.before == nil {
			p.before = map[string][]time.Time{}
		}
		p.before[account] = append(slices.DeleteFunc(p.before[account], func(end time.Time) bool { return now.Sub(end) >= longestGap }), last)
	}
	p.ended[account] = now
}

// freeAtLocked is when a sign-in is free for a new stream, beside its leases other than l.
func (p *loginPool) freeAtLocked(source, id string, l *loginLease, limit int, gap time.Duration, now time.Time) time.Time {
	others := 0
	for _, other := range p.live {
		if other != l && other.source == source && other.accountID == id && !other.lost.Load() {
			others++
		}
	}
	var ends []time.Time
	if at := p.ended[source+"\x00"+id]; !at.IsZero() {
		ends = append(slices.Clone(p.before[source+"\x00"+id]), at)
	}
	return freeAt(ends, limit, others, gap, now)
}

// lineWaits reports that a new stream of account would have to wait for its line. Of a
// pool of sign-ins only the one that is taken can tell (newStreamAt).
func (s *Service) lineWaits(ctx context.Context, account string, now time.Time) bool {
	e, err := s.sourceEntry(ctx, account)
	if err != nil || e.pool != nil && (e.pool.LoginPool || len(e.pool.Logins) > 0) {
		return false
	}
	r := &s.inputRelay.taps
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.pace[account]
	return p != nil && freeAt(p.ends, e.limit, r.inUseLocked(account), e.gap, now).After(now)
}

// noSpareLocked reports that an account has no line left beside the one that is being
// opened.
func (r *tapRegistry) noSpareLocked(account string, limit int) bool {
	return limit == 1 || limit > 1 && max(len(r.bySource[account]), r.inUseLocked(account)) >= limit
}

// mayBeFull reports that an account has no line left, or that nobody told how many it has.
func (r *tapRegistry) mayBeFull(account string, limit int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return limit <= 0 || r.noSpareLocked(account, limit)
}

// lineAsks is what one start waits for, by account: of several inputs on it one is asked at
// each turn.
type lineAsks struct {
	next  map[string]lineTurn
	over  map[string]bool // the accounts that get no more turns; true where the account itself is full
	asked map[string]bool // the inputs that have had an answer
	left  map[string]*leaving
}

// lineTurn is when an account is asked again, as far as that is known: it can also wait for
// the end of a stream that has not come yet.
type lineTurn struct {
	at, since time.Time
	latest    time.Time // closings that follow each other put it off until then
	ending    time.Time // until when a stream that Ether ends itself may take
	err       error     // the refusal it follows
	left      *leaving
	need      need // who may give way for it (askLineAgain)
}

const (
	ownStream = 5 * time.Second // when Ether itself is ending a stream
	stopLook  = 50 * time.Millisecond
)

// refused ends the turns of an account.
func (a *lineAsks) refused(account string, err error) (again, soon bool) {
	if _, had := a.next[account]; had {
		if a.over == nil {
			a.over = map[string]bool{}
		}
		a.over[account] = a.over[account] || ofAccount(err)
	}
	return false, false
}

// ofAccount reports a refusal that goes for every input of an account. Any other can be about
// the one input it was given for, and the next one is asked as if nothing had been said.
func ofAccount(err error) bool {
	return saysFull(err) || tooManyRequests(err) || errors.Is(err, ErrProviderBusy) || errors.As(err, new(*othersRefusal))
}

// turn is what an input waits for before it is asked.
func (a *lineAsks) turn(account, input string) (turn lineTurn, waits bool) {
	turn, waits = a.next[account]
	return turn, waits && (a.asked[input] || ofAccount(turn.err))
}

// skips reports an input that is not asked any more.
func (a *lineAsks) skips(account, input string) bool {
	full, over := a.over[account]
	return over && (full || a.asked[input])
}

// awaitTurn holds the start until the turn of its input has come, and returns the context to
// open it in. Meanwhile the channel its viewer has left ends as soon as it counts as left. An
// error is the refusal it ends with: no line closed, or the provider told somebody else at
// this very turn that it is still full.
func (s *Service) awaitTurn(ctx context.Context, c Channel, src StreamSource, turn lineTurn) (context.Context, error) {
	taps, account := &s.inputRelay.taps, providerSourceID(c, src)
	n, quiet := turn.need, false
	for {
		if at := taps.closed(account); at.After(turn.since) {
			s.inputRelay.door.beforeClose(c.ID, src.ID, at.Add(lineNoticed))
			if turn.latest.IsZero() {
				turn.latest = at.Add(4 * lineNoticed)
			}
			turn.since, turn.at = at, at.Add(lineNoticed)
			if turn.at.After(turn.latest) {
				turn.at = turn.latest
			}
		}
		now, patience := time.Now(), patienceOf(ctx)
		if !turn.at.IsZero() && !now.Before(turn.at) {
			break
		}
		if !turn.at.IsZero() && patience.over() {
			turn.at = now // once more and not again (askLineAgain); the turn itself stays for others
			break
		}
		if patience.over() {
			return ctx, &notClosed{turn.err}
		}
		if turn.left != nil {
			if pressOf(ctx).endLeftFor(ctx, n) {
				turn.ending = now.Add(ownStream)
			}
			if in := pressOf(ctx).goneSoon(n); turn.at.IsZero() && !now.Before(turn.ending) && (in == time.Millisecond || quiet && in == 0) {
				turn.at = now // it is gone, or there again: before it ends the provider is asked
				break
			} else if quiet = in > 0; turn.at.IsZero() && !now.Before(turn.ending) && !turn.left.worth(ctx, pressOf(ctx), n) {
				return ctx, &notClosed{turn.err}
			}
		} else if turn.at.IsZero() && !now.Before(turn.ending) {
			return ctx, &notClosed{turn.err}
		}
		if !patience.pause(ctx) {
			return ctx, ctx.Err()
		}
	}
	left, end := patienceOf(ctx).begin()
	wait, cancel := context.WithTimeout(ctx, max(left, stopLook))
	ask, err := taps.askFor(wait, account, turn.at)
	cancel()
	end()
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return ctx, &notClosed{turn.err}
	}
	if err != nil {
		return ctx, err
	}
	context.AfterFunc(ctx, ask.done)
	return context.WithValue(ctx, lineTurnKey{}, ask), nil
}

// notClosed is the refusal of a start that waited for the end of a stream, in vain.
type notClosed struct{ error }

func (e *notClosed) Unwrap() error { return e.error }

// othersRefusal is what the provider told somebody else who asked for the same line. It says
// that the account is full, and nothing of this channel.
type othersRefusal struct{ error }

func (e *othersRefusal) Unwrap() error { return e.error }

// turnAsk is the one opening of an account at a turn. Several who wait for the same line ask
// one after another, and once the provider has said that it is full that goes for them all.
// It ends with the attempt that holds it.
type turnAsk struct {
	at    time.Time
	over  chan struct{}
	once  sync.Once
	ended time.Time
	full  error
	sign  atomic.Int64 // when it last moved on
	paced atomic.Bool  // it waits for its place among the openings of the account
}

// asks notes that the request goes out.
func (a *turnAsk) asks() {
	if a != nil {
		a.sign.Store(time.Now().UnixNano())
	}
}

// waitsInLine notes that Ether itself spaces it from the opening before.
func (a *turnAsk) waitsInLine(on bool) {
	if a != nil {
		a.paced.Store(on)
		a.asks()
	}
}

func (a *turnAsk) end(full error) {
	if a != nil {
		a.once.Do(func() { a.full, a.ended = full, time.Now(); close(a.over) })
	}
}

func (a *turnAsk) done() { a.end(nil) }

// askWait is how long the next one waits for one that doesn't move on. The request of an
// opening has ended before: nobody asks while the answer to somebody else may still come.
const askWait = steadyProbeBudget + 2*time.Second

// answerLasts is how long the last answer at the last turn goes for whoever presses then.
// Later each press asks: another program may have given the line back.
const answerLasts = 3 * time.Second

func (r *tapRegistry) askFor(ctx context.Context, account string, at time.Time) (*turnAsk, error) {
	for {
		r.mu.Lock()
		before := r.asking[account]
		free := before == nil
		if !free {
			select {
			case <-before.over:
				if before.full != nil && before.at.Equal(at) {
					r.mu.Unlock()
					return nil, &othersRefusal{before.full}
				}
				free = true
			default:
			}
		}
		if free {
			for of, old := range r.asking {
				select {
				case <-old.over:
					if time.Since(old.ended) > heldAfterClose {
						delete(r.asking, of)
					}
				default:
				}
			}
			if r.asking == nil {
				r.asking = map[string]*turnAsk{}
			}
			ask := &turnAsk{at: at, over: make(chan struct{})}
			ask.asks()
			r.asking[account] = ask
			r.mu.Unlock()
			return ask, nil
		}
		r.mu.Unlock()
		tick := time.NewTicker(stopLook)
		for waits := true; waits; {
			select {
			case <-before.over:
				waits = false
			case <-tick.C:
				if !before.paced.Load() && time.Since(time.Unix(0, before.sign.Load())) > askWait {
					before.done()
				}
			case <-ctx.Done():
				tick.Stop()
				return nil, ctx.Err()
			}
		}
		tick.Stop()
	}
}

// knownFull is the provider's word that an account is full, if it was given since the last
// close and another turn is still to come or that was the last one a moment ago.
func (r *tapRegistry) knownFull(account string, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	ask := r.asking[account]
	if ask == nil {
		return nil
	}
	select {
	case <-ask.over:
	default:
		return nil
	}
	closed := r.closedLocked(account)
	if ask.full == nil || ask.at.Before(closed) || nextAsk(closed, now).IsZero() && now.Sub(ask.ended) > answerLasts {
		return nil
	}
	return &othersRefusal{ask.full}
}

func (r *tapRegistry) closed(source string) time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closedLocked(source)
}

// lineTurnKey marks the opening of a turn. A sign-in that rests because it was full is asked.
type lineTurnKey struct{}

func turnOf(ctx context.Context) *turnAsk {
	ask, _ := ctx.Value(lineTurnKey{}).(*turnAsk)
	return ask
}

// askLineAgain decides whether a refused input gets another turn in this start. A provider
// that names no number tells only now that it is full: whatever may end for this press ends
// now (makeRoom), or once it counts as left (awaitTurn).
// soon tells that the input was asked before the provider could notice the end.
func (s *Service) askLineAgain(ctx context.Context, asks *lineAsks, c Channel, src StreamSource, err error) (again, soon bool) {
	account := providerSourceID(c, src)
	if account == "" || ctx.Err() != nil || !noPlace(err) && !errors.Is(err, ErrProviderBusy) {
		return false, false
	}
	inVain := errors.As(err, new(*notClosed))
	if !inVain && !errors.Is(err, ErrProviderBusy) && !errors.As(err, new(*othersRefusal)) {
		if asks.asked == nil {
			asks.asked = map[string]bool{}
		}
		asks.asked[src.ID] = true
	}
	_, over := asks.over[account]
	if _, had := asks.next[account]; inVain || over || had && patienceOf(ctx).over() {
		return asks.refused(account, err)
	}
	taps, now := &s.inputRelay.taps, time.Now()
	turn := lineTurn{err: err}
	limit := s.sourceConnectionLimit(ctx, account)
	may, played := saysFull(err) || taps.mayBeFull(account, limit), s.playedBefore(c, src, err)
	// Somebody else gives way only where the account is known to be full: the provider says
	// it, the stated number is reached, or nobody stated one and this channel has played. Until
	// then only an app that no longer asks for anything does: nobody watches there. What the
	// provider said some time ago, while the channel rests (openingDoor), shows nothing.
	full, looked := may && (limit > 0 || saysFull(err) || played && !Diagnose("source_start", err).early), false
	// So not even that one gives way for it: the end of the rest comes first (startWhenOpen).
	// And only an answer that means a full account, or no access, is worth waiting for somebody.
	last := Diagnose("source_start", err)
	turn.need = need{account: account, channel: c.ID, own: !may || !full && (last.early || !refusedStatus(last.UpstreamStatus)), gone: !full}
	if pressOf(ctx) != nil {
		if held := taps.inUse(account) > 0; held {
			if asks.left == nil {
				asks.left = map[string]*leaving{}
			}
			if asks.left[account] == nil {
				asks.left[account] = &leaving{}
			}
			turn.left = asks.left[account]
			// While a line should be free, a refusal that can be about this channel alone ends
			// only what this viewer has left already. An app may be about to close its old one.
			turn.left.only = !may && !played
		}
		if turn.left == nil || !turn.left.only {
			for again, waited := true, false; again; {
				if again, waited = s.makesRoom(ctx, need{account: account, channel: c.ID, own: true}); waited {
					looked = looked || again
				} else if again {
					turn.ending = now.Add(ownStream)
				}
			}
		}
	}
	taps.oldStreams(account, now)
	turn.at, turn.since = taps.nextTurn(account, now)
	if looked && turn.at.IsZero() && turn.ending.IsZero() {
		turn.at = time.Now() // the refusal is from before the wait
	}
	// What came free may be enough, and a provider can take seconds to notice: it is asked at
	// every turn before anybody else's channel ends.
	if may && (full || !last.early) && turn.at.IsZero() && turn.ending.IsZero() && pressOf(ctx) != nil {
		if again, waited := s.makesRoom(ctx, need{account: account, channel: c.ID, gone: !full}); waited && again {
			turn.at = time.Now()
		} else if again {
			turn.ending = now.Add(ownStream)
			turn.at, turn.since = taps.nextTurn(account, now)
		}
	}
	if turn.at.IsZero() && !now.Before(turn.ending) && (turn.left == nil || !turn.left.worth(ctx, pressOf(ctx), turn.need)) {
		return asks.refused(account, err)
	}
	if deadline, ok := ctx.Deadline(); ok && !turn.at.Before(deadline) {
		return asks.refused(account, err)
	}
	if asks.next == nil {
		asks.next = map[string]lineTurn{}
	}
	// Beside each other one input can be told that the account is full and another only that it
	// is refused: the first goes for them all until the turn has come.
	if old, had := asks.next[account]; had && ofAccount(old.err) && !ofAccount(err) && (old.at.IsZero() || now.Before(old.at)) {
		turn.err = old.err
	}
	asks.next[account] = turn
	return true, !turn.since.IsZero() && s.inputRelay.door.beforeClose(c.ID, src.ID, turn.since.Add(lineNoticed))
}

// linesSaid is ErrProviderBusy with who says that no line is free. Everything decides by
// the first; only what people are told goes by the second.
type linesSaid struct {
	taken       core.LinesTaken
	account     string
	inUse, most int // the provider's own figures, where it gave them
}

func (*linesSaid) Error() string { return ErrProviderBusy.Error() }
func (*linesSaid) Unwrap() error { return ErrProviderBusy }

// lineWatchers names who watches what on account, for a viewer who may know it: the owner
// everybody, anybody else only themself. It is empty unless that accounts for every line.
func (s *Service) lineWatchers(u *core.User, account string, lines int) (watching []string) {
	if u == nil {
		return nil
	}
	channels := map[string]bool{}
	s.mu.Lock()
	sessions := slices.Collect(maps.Values(s.sessions))
	s.mu.Unlock()
	slices.SortFunc(sessions, func(a, b *session) int { return a.info.StartedAt.Compare(b.info.StartedAt) })
	for _, ss := range sessions {
		ss.mu.Lock()
		on := ss.ready && !ss.closed && ss.recorder == nil && ss.holdsAccountLocked(account)
		user, who, channel := ss.info.UserID, ss.view.Username, ss.info.Channel
		ss.mu.Unlock()
		if !on || user != u.ID && !u.IsOwner {
			continue
		}
		name := channel.Name
		if user != u.ID {
			if who == "" {
				continue
			}
			name = who + ": " + name
		}
		if !channels[channel.ID] {
			channels[channel.ID] = true
			watching = append(watching, name)
		}
	}
	if len(channels) < lines {
		return nil
	}
	return watching
}

// lineInUse words the last refusal of a start as what it is where Ether knows: every line of
// the account is taken by a stream of its own, or by one that has just ended. Where nobody
// told how many lines there are, the provider has to say so itself, or the channel has to
// have played before: the same answer can mean a wrong password or a channel outside the
// package.
func (s *Service) lineInUse(ctx context.Context, c Channel, src StreamSource, err error) error {
	account := providerSourceID(c, src)
	if account == "" || !noPlace(err) || errors.Is(err, ErrProviderBusy) {
		return err
	}
	taken := core.LinesProvider
	if !saidFull(err) && !errors.As(err, new(*othersRefusal)) {
		taken = core.LinesRefused
		taps, limit := &s.inputRelay.taps, s.sourceConnectionLimit(ctx, account)
		held := taps.inUse(account) > 0 || time.Since(taps.closed(account)) < heldAfterClose
		if !held || (limit <= 0 || !taps.mayBeFull(account, limit)) && !s.playedBefore(c, src, err) {
			return err
		}
	}
	last := Diagnose("source_start", err) // a channel that rests is asked for when it may be (startWhenOpen)
	return &TuneError{Code: frontend.ProviderBusyCode, Stage: "source_start", RetryAfter: 5 * time.Second, early: last.early, askAt: last.askAt, cause: &linesSaid{taken: taken, account: account}, ownerCause: err}
}

// likelyFull words the refusal a viewer is told: nobody stated how many lines there are, the
// provider refuses a channel that has never played, and Ether has a stream of that account
// open. Most likely it is full. That is a guess: it is for the person alone, and nothing may
// decide by it. account is the one that refused.
func (s *Service) likelyFull(ctx context.Context, u *core.User, c Channel, err error) (told error, account string) {
	var tune *TuneError
	if errors.Is(err, ErrProviderBusy) || !errors.As(err, &tune) || !refusedStatus(tune.UpstreamStatus) {
		return nil, ""
	}
	if normalizeStreamSources(&c) != nil {
		return nil, ""
	}
	accounts := channelAccounts(c)
	for _, src := range c.StreamSources {
		refused := slices.ContainsFunc(tune.Inputs, func(in TuneInputFailure) bool { return in.Input == src.ID && refusedStatus(in.UpstreamStatus) })
		refused = refused || len(tune.Inputs) == 0 && len(accounts) == 1
		if account = providerSourceID(c, src); refused && slices.Contains(accounts, account) && s.sourceConnectionLimit(ctx, account) <= 0 && s.inputRelay.taps.inUse(account) > 0 {
			return s.wrapProviderConnectionCap(ctx, u, account, &TuneError{Code: frontend.ProviderBusyCode, Stage: "source_start", RetryAfter: 5 * time.Second, cause: &linesSaid{taken: core.LinesRefused, account: account}, ownerCause: err}), account
		}
	}
	return nil, ""
}

// playedBefore reports a refusal of a channel that has played: it is about the account, and
// not about this one channel. Any other answer can mean a fault of the provider.
func (s *Service) playedBefore(c Channel, src StreamSource, err error) bool {
	var tune *TuneError
	return errors.As(err, &tune) && refusedStatus(tune.UpstreamStatus) && !s.sourceStatus(c.ID, src).LastPlayed.IsZero()
}

// saysFull reports an answer that means nothing but that too many streams are open. What the
// provider said before the channel rests (openingDoor) is no answer.
func saysFull(err error) bool {
	return !Diagnose("source_start", err).early && saidFull(err)
}

func saidFull(err error) bool {
	if refusedInText(err) {
		return true
	}
	var tune *TuneError
	if !errors.As(err, &tune) {
		return false
	}
	switch tune.UpstreamStatus {
	case 458, 469, 509:
		return true
	}
	return false
}

// heldAfterClose is how long a provider may count a stream that has ended.
const heldAfterClose = 10 * time.Second

// beforeClose reports an opening of a channel's source that came before the provider could
// notice the end of the stream whose line it needs. The next one need not keep its distance
// from that. It counts all the same, and a channel that rests goes on resting.
func (d *openingDoor) beforeClose(channel, source string, noticed time.Time) (early bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for key, o := range d.inputs {
		if (key == openingKey(channel, source) || strings.HasPrefix(key, openingKey(channel, source)+"\x00")) && o.failed > 0 && o.opened.Before(noticed) {
			if early = true; o.failed < openingBurst {
				o.last = time.Time{}
			}
		}
	}
	return early
}

type startKey struct{}

// opensStart marks the one opening a start has its input for. What the input opens later,
// after a break, is no start and waits as it always did.
func (g *inputGrant) opensStart(ctx context.Context) context.Context {
	if !g.starting.Swap(false) {
		return ctx
	}
	return context.WithValue(ctx, startKey{}, true)
}

func isStart(ctx context.Context) bool { return ctx.Value(startKey{}) != nil }

// markStart tells an input that the start it is opened for asks again by itself after a
// refusal (askLineAgain); again tells that it did already.
func (s *Service) markStart(ctx context.Context, ss *session, again bool) {
	s.inputRelay.mu.Lock()
	g := s.inputRelay.bySess[ss]
	s.inputRelay.mu.Unlock()
	if g == nil {
		return
	}
	g.starting.Store(true)
	g.turn.Store(turnOf(ctx))
	tx, _ := ctx.Value(deviceSwitchKey{}).(*deviceSwitch)
	g.lineBusy.Store(again || tx != nil && tx.holds(g.source))
}

func (s *Service) startsAgain(ss *session) bool {
	g := s.healthGrant(ss)
	return g != nil && g.lineBusy.Load()
}

// holds reports an older stream of this viewer on account that may end for this press.
func (tx *deviceSwitch) holds(account string) bool {
	n := need{account: account}
	if lookAlike(tx.caps) {
		return len(tx.leavers(context.Background(), n)) > 0
	}
	tx.s.mu.Lock()
	defer tx.s.mu.Unlock()
	on, unsure := tx.previousOnLocked(n)
	return unsure || len(on) != 0
}

// spareLine is a line that nobody waits for: a backup made ready, a replacement for a
// stream that stalls, a piece fetched ahead, a list of films read in the background.
type spareLine struct {
	kept     func() bool // a running recording needs it; nil if none can
	end      func() <-chan struct{}
	borrowed bool // for background work (borrowLine)

	mu     sync.Mutex
	ending *closing // since somebody asked for it
}

type spareKey struct{}

// holdSpare notes a spare line; end gives it back before it returns.
func (r *tapRegistry) holdSpare(account string, end func()) (forget func()) {
	return r.holdSpareFor(account, nil, func() <-chan struct{} { return aside(end) })
}

// aside runs what may take long beside its caller, who waits for it as long as they may.
func aside(run func()) <-chan struct{} {
	done := make(chan struct{})
	go func() { defer close(done); run() }()
	return done
}

// holdSpareFor is holdSpare for a line that a recording may need. Then end leaves it and
// returns nil: it has to look under the lock under which it takes the line. Otherwise what
// it returns is closed once the line is free.
func (r *tapRegistry) holdSpareFor(account string, kept func() bool, end func() <-chan struct{}) (forget func()) {
	if r == nil {
		return func() {}
	}
	return r.hold(account, &spareLine{end: end, kept: kept})
}

func (r *tapRegistry) hold(account string, line *spareLine) (forget func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.spares == nil {
		r.spares = map[string][]*spareLine{}
	}
	r.spares[account] = append(r.spares[account], line)
	return func() { r.forgetSpare(account, line) }
}

func (r *tapRegistry) forgetSpare(account string, line *spareLine) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if left := slices.DeleteFunc(slices.Clone(r.spares[account]), func(l *spareLine) bool { return l == line }); len(left) > 0 {
		r.spares[account] = left
	} else {
		delete(r.spares, account)
	}
}

// endSpares gives every spare line of an account back to somebody who needs one, and reports
// whether to ask for a line again (awaitClosing).
func (r *tapRegistry) endSpares(ctx context.Context, account string) bool {
	if ctx.Err() != nil {
		return false
	}
	r.mu.Lock()
	lines := slices.Clone(r.spares[account])
	r.mu.Unlock()
	var ending []*closing
	for _, line := range lines {
		if c := r.endSpare(account, line); c != nil {
			ending = append(ending, c)
		}
	}
	return awaitClosing(ctx, ending)
}

// endSpare returns nil if the line isn't given back.
func (r *tapRegistry) endSpare(account string, line *spareLine) *closing {
	line.mu.Lock()
	defer line.mu.Unlock()
	if line.ending == nil {
		if done := line.end(); done != nil {
			line.ending = closes(func() { <-done; r.forgetSpare(account, line) })
		}
	}
	return line.ending
}

// endBorrowed takes back what background work has borrowed of an account. Where nobody says
// how many lines there are, no press finds the account full that would do it.
func (r *tapRegistry) endBorrowed(ctx context.Context, account string) {
	r.mu.Lock()
	lines := slices.Clone(r.spares[account])
	r.mu.Unlock()
	var ending []*closing
	for _, line := range lines {
		if line.borrowed {
			if c := r.endSpare(account, line); c != nil {
				ending = append(ending, c)
			}
		}
	}
	awaitClosing(ctx, ending)
}

// borrowLine lends one connection of the account of an input for a short look in the
// background. It is never the last one, there is none while a viewer waits or a recording
// runs on the account, and whoever needs it has it back. Where nobody says how many lines
// there are, only an account with nothing open lends one, and any press takes it back.
// A pool of sign-ins lends only while nothing of it plays.
//
// Read raw with headers, and call done when the read is over. stop must end the read and
// return once the connection is closed. ErrProviderBusy means not now.
func (s *Service) borrowLine(ctx context.Context, c Channel, src StreamSource, stop func()) (raw string, headers http.Header, done func(), err error) {
	headers, err = s.upstreamHeaders(ctx, c, src)
	if err != nil {
		return "", nil, nil, err
	}
	account := providerSourceID(c, src)
	if account == "" {
		return src.URL, headers, func() {}, nil
	}
	entry, err := s.sourceEntry(ctx, account)
	if err != nil {
		return "", nil, nil, err
	}
	taps := &s.inputRelay.taps
	pooled := entry.pool != nil && (entry.pool.LoginPool || len(entry.pool.Logins) > 0)
	var release func()
	switch {
	case entry.limit > 0:
		release, err = taps.reserveSpare(account, entry.limit, false)
	case !taps.wanted(account) && time.Since(taps.closed(account)) >= heldAfterClose:
		release, err = taps.reserve(account, 1, false) // only one with nothing open
	default:
		err = ErrProviderBusy
	}
	if err != nil {
		return "", nil, nil, err
	}
	// The line is there to be taken back before anything else is looked at: whoever comes
	// from here on finds it, and has it once this call is through.
	var (
		lease *loginLease // written before settled is closed
		gone  atomic.Bool // somebody took the line back
	)
	settled := make(chan struct{})
	defer close(settled)
	free := sync.OnceFunc(func() {
		release()
		if lease != nil {
			s.releaseLogin(lease)
		}
	})
	// The provider counted it, and a while after its end perhaps still.
	closed := sync.OnceFunc(func() {
		free()
		taps.noteProviderRelease(account, false, time.Now())
		taps.streamEnded(account)
	})
	forget := taps.hold(account, &spareLine{borrowed: true, end: func() <-chan struct{} {
		gone.Store(true)
		return aside(func() { stop(); <-settled; closed() })
	}})
	drop := func() {
		forget()
		free()
	}
	if s.recordingOn(account) || pooled && s.loginPool.playing(account) {
		drop()
		return "", nil, nil, ErrProviderBusy
	}
	raw = src.URL
	if pooled {
		if lease, err = s.leaseLoginFor(ctx, entry, account, src.URL, headers, providerInputKey(src.URL, headers, src.Headers)); err != nil {
			drop()
			return "", nil, nil, err
		}
		if lease != nil {
			lease.served.Store(true) // its end is a stream's end (releaseLogin)
			s.loginPool.mu.Lock()
			lease.onLost = func() { go stop() } // called under the pool's lock, which done needs
			s.loginPool.mu.Unlock()
			raw, headers = lease.raw, lease.headers
		}
	}
	if gone.Load() { // taken back before it could be used
		return "", nil, nil, ErrProviderBusy
	}
	return raw, headers, sync.OnceFunc(func() {
		forget()
		closed()
	}), nil
}

// recordingOn reports a recording that runs on an account, or keeps a line of it.
func (s *Service) recordingOn(account string) bool {
	r := &s.inputRelay.taps
	r.mu.Lock()
	kept := len(r.kept[account]) > 0
	r.mu.Unlock()
	if kept || r.keepsSpare([]string{account}) {
		return true
	}
	s.mu.Lock()
	sessions := slices.Collect(maps.Values(s.sessions))
	s.mu.Unlock()
	return slices.ContainsFunc(sessions, func(ss *session) bool {
		ss.mu.Lock()
		defer ss.mu.Unlock()
		return ss.recorder != nil && !ss.closed && ss.holdsAccountLocked(account)
	})
}

// keepsSpare reports such a line of a running recording on one of these accounts.
func (r *tapRegistry) keepsSpare(accounts []string) bool {
	r.mu.Lock()
	var lines []*spareLine
	for _, account := range accounts {
		lines = append(lines, r.spares[account]...)
	}
	r.mu.Unlock()
	return slices.ContainsFunc(lines, func(line *spareLine) bool { return line.kept != nil && line.kept() })
}

// reserveSpare is reserve for a spare line. It takes none while somebody waits for one, and
// never the last: whoever presses next would have to wait until the provider has noticed its
// end. Only what replaces a silent stream may have that one.
func (r *tapRegistry) reserveSpare(account string, limit int, replaces bool) (func(), error) {
	if r.wanted(account) || limit == 1 && !replaces {
		return nil, ErrProviderBusy
	}
	if limit > 1 && !replaces {
		limit--
	}
	return r.reserve(account, limit, false)
}

func (r *tapRegistry) wanted(account string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return account != "" && r.waitingViewers[account] > 0
}

// lendLine lets what Ether reads ahead or in the background go on with a reserved line
// until somebody needs it. stop ends the reading.
func (r *tapRegistry) lendLine(account string, release, stop func()) (done func()) {
	free := sync.OnceFunc(release)
	forget := r.holdSpare(account, func() {
		stop()
		free()
		r.noteProviderRelease(account, false, time.Now())
	})
	return func() { forget(); free() }
}

type keptInputKey struct{}

// keepLine lets the converted output of ss go on with the connection its input was looked
// at with. That stays open for the output to join until letGo, or until anything else needs
// the line.
func (s *Service) keepLine(ctx context.Context, ss *session) (_ context.Context, letGo func()) {
	kept := &session{ctx: ss.ctx, info: ss.info, user: ss.user, caps: ss.caps, inputSource: ss.inputSource}
	s.transferInput(ss, kept)
	letGo = func() { s.revokeInput(kept) }
	if g := s.healthGrant(kept); g != nil {
		forget := s.inputRelay.taps.holdSpare(g.source, letGo)
		letGo = func() { forget(); s.revokeInput(kept) }
	}
	return context.WithValue(ctx, keptInputKey{}, ss.inputSource.ID), letGo
}

// keptFirst puts the input whose connection is kept before the others.
func keptFirst(ctx context.Context, srcs []StreamSource) []StreamSource {
	id, _ := ctx.Value(keptInputKey{}).(string)
	if i := slices.IndexFunc(srcs, func(src StreamSource) bool { return src.ID == id }); i > 0 {
		srcs = slices.Concat(srcs[i:i+1], srcs[:i], srcs[i+1:])
	}
	return srcs
}

// fullFor is a refusal as the others who wait for the same line may take it for theirs.
func fullFor(err error) error {
	if saysFull(err) {
		return err
	}
	return nil
}
