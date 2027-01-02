package livetv

import (
	"context"
	"reflect"
	"slices"
	"sync"
	"time"
)

// pressWait is how long a press waits in all for what may still come free: a place, a line,
// a converter. All its inputs share it. An opening that is under way has limits of its own
// and uses up nothing of this. Where nothing can come free nobody waits.
const pressWait = 35 * time.Second

// patience is what a press has waited so far. Waits that run side by side count once.
type patience struct {
	mu    sync.Mutex
	spent time.Duration
	on    int       // waits under way
	since time.Time // when the first of them began
}

// patienceOf is that of the press of ctx. What waits without a press has its own.
func patienceOf(ctx context.Context) *patience {
	if tx := pressOf(ctx); tx != nil {
		return &tx.patience
	}
	return &patience{}
}

func (p *patience) leftLocked(now time.Time) time.Duration {
	left := pressWait - p.spent
	if p.on > 0 {
		left -= now.Sub(p.since)
	}
	return max(left, 0)
}

func (p *patience) over() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.leftLocked(time.Now()) == 0
}

// begin starts a wait, which may last for left; end ends it.
func (p *patience) begin() (left time.Duration, end func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	left = p.leftLocked(now)
	if p.on == 0 {
		p.since = now
	}
	p.on++
	return left, sync.OnceFunc(func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.on--; p.on == 0 {
			p.spent += time.Since(p.since)
		}
	})
}

// pause waits a moment before it is looked at again.
func (p *patience) pause(ctx context.Context) bool {
	left, end := p.begin()
	defer end()
	return sleepCtx(ctx, min(stopLook, left))
}

// until waits for came, and reports whether it had to wait and could.
func (p *patience) until(ctx context.Context, came <-chan struct{}) (waited bool) {
	select {
	case <-came:
		return false
	default:
	}
	left, end := p.begin()
	defer end()
	if left == 0 {
		return false
	}
	timer := time.NewTimer(left)
	defer timer.Stop()
	select {
	case <-came:
	case <-timer.C:
	case <-ctx.Done():
	}
	return true
}

// ends runs what ends a stream. It goes on by itself where the press can't wait any longer:
// the place is free once it is, and is counted then.
func (p *patience) ends(ctx context.Context, end func()) {
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		end()
	}()
	p.until(ctx, ended)
}

// closing is something that was told to end. Its place may come free for placeComes. What
// takes longer hangs: nobody waits for it any more, or takes it for a place.
type closing struct {
	since        time.Time
	ended        chan struct{}
	capacityOnly bool // an unrelated writer, worth waiting for only when out of slots
}

// closes runs end beside its caller, and is over once it has returned.
func closes(end func()) *closing {
	c := &closing{since: time.Now(), ended: make(chan struct{})}
	go func() { defer close(c.ended); end() }()
	return c
}

func (c *closing) left() time.Duration { return max(placeComes-time.Since(c.since), 0) }

func pendingClosings(all []*closing) []*closing {
	return slices.DeleteFunc(all, func(c *closing) bool {
		select {
		case <-c.ended:
			return true
		default:
			return false
		}
	})
}

// Wait for the first place, including ones already closing when this press
// arrived. Select directly so neither a press nor a hung close leaves any
// waiter goroutines behind. Actual admission always rechecks the reservation.
func awaitClosing(ctx context.Context, all []*closing) bool {
	if len(all) == 0 || ctx.Err() != nil {
		return false
	}
	var cases []reflect.SelectCase
	var deadline time.Time
	for _, c := range all {
		select {
		case <-c.ended:
			return true
		default:
		}
		if c.left() == 0 {
			continue
		}
		deadline = maxTime(deadline, c.since.Add(placeComes))
		cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(c.ended)})
	}
	if len(cases) == 0 {
		return false
	}
	left, end := patienceOf(ctx).begin()
	defer end()
	if left = min(left, time.Until(deadline)); left <= 0 {
		return false
	}
	timer := time.NewTimer(left)
	defer timer.Stop()
	timeout := len(cases)
	cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(timer.C)}, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(ctx.Done())})
	chosen, _, _ := reflect.Select(cases)
	return ctx.Err() == nil && (chosen < timeout || pressOf(ctx) != nil)
}

// takeLocked is the one way in which a press ends a channel: it takes it off the list, and
// the caller closes it. A press that was given up takes none. Caller holds s.mu.
func (s *Service) takeLocked(ctx context.Context, id string) *session {
	ss := s.sessions[id]
	if ss == nil || ctx.Err() != nil {
		return nil
	}
	delete(s.sessions, id)
	return ss
}
