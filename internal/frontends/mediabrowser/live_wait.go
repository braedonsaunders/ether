package mediabrowser

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// Swiftfin gives up after 20 seconds and Android TV after 30. The provider
// may still be opening, or waiting for the previous channel to let go.
const liveAppWait = 18 * time.Second

type livePlayer struct {
	viewer int64
	device string
}

type liveStarts struct {
	mu       sync.Mutex
	byPlayer map[livePlayer]*liveStart
}

type liveStart struct {
	channel string
	caps    frontend.ClientCaps
	cancel  context.CancelFunc
	next    chan livePress
	work    context.Context
	waiters int
}

type livePress struct {
	ctx    context.Context
	access frontend.SessionAccess
	stream frontend.StreamRequest
	reply  chan liveAnswer
}

type liveAnswer struct {
	plan            frontend.PlayPlan
	session         frontend.Session
	url             string
	err             error
	planned, opened time.Time
}

// Count only the part of a shared opening that this request waited for.
func (a *liveAnswer) timings(start time.Time) (plan, open, stream time.Duration) {
	plan = max(0, a.planned.Sub(start))
	open = max(0, a.opened.Sub(start)-plan)
	return plan, open, time.Since(start) - plan - open
}

func (i *instance) shortLiveWait(dev frontend.Device) bool {
	return i.protocol == "jellyfin" && dev.ID != "" &&
		(strings.EqualFold(dev.Client, "Swiftfin") || frontend.JellyfinAndroidTVClient(dev.Client))
}

// Include capability and guide lookups in the same budget as the tune.
func (i *instance) liveRequest(r *http.Request, dev frontend.Device, id string, requested time.Time) (*http.Request, context.CancelFunc) {
	if i.shortLiveWait(dev) {
		_, channelErr := ids.ParseGUID(ids.Channel, id)
		_, programmeErr := ids.ParseGUID(ids.Programme, id)
		if channelErr == nil || programmeErr == nil {
			ctx, cancel := context.WithDeadlineCause(r.Context(), requested.Add(liveAppWait), frontend.ErrPrepareSlow)
			return r.WithContext(ctx), cancel
		}
	}
	return r, func() {}
}

func (i *instance) liveTarget(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, id string) (channel, name string) {
	var err error
	if _, e := ids.ParseGUID(ids.Programme, id); e == nil {
		p, e := i.host.LiveTV.ResolveProgrammeGUID(r.Context(), v, id, i.programmeLookupQuery(r))
		channel, name, err = p.ChannelID, p.Title, e
	} else {
		ch, e := i.host.LiveTV.ResolveChannelGUID(r.Context(), v, id)
		channel, name, err = ch.ID, ch.Name, e
	}
	if context.Cause(r.Context()) == frontend.ErrPrepareSlow {
		i.liveTuneError(w, r, frontend.ErrPrepareSlow)
		return "", ""
	}
	if err != nil || channel == "" {
		http.NotFound(w, r)
		return "", ""
	}
	return channel, name
}

// planPlayback joins a retry before it can queue behind its own broker
// device gate. Only the apps with a short wait open the channel here.
func (i *instance) planPlayback(ctx context.Context, req frontend.PlanRequest, stream frontend.StreamRequest) (frontend.PlayPlan, *liveAnswer, error) {
	if !req.Intent.Estimate && i.shortLiveWait(req.Device) {
		player := livePlayer{req.Viewer.ID, req.Device.ID}
		if f := i.channelStart(ctx, player, req); f != nil {
			answer := f.wait(ctx, req, stream)
			starts := &i.liveStarts
			starts.mu.Lock()
			f.waiters--
			if !errors.Is(context.Cause(ctx), frontend.ErrPrepareSlow) {
				starts.dropIdleLocked(player, f)
			}
			starts.mu.Unlock()
			return answer.plan, &answer, answer.err
		}
	}
	plan, err := i.host.Sessions.Plan(ctx, req)
	return plan, nil, err
}

// Serialize expiry with joining so a retry never inherits a closing session.
func (s *liveStarts) dropIdleLocked(player livePlayer, f *liveStart) {
	if s.byPlayer[player] == f && f.waiters == 0 {
		delete(s.byPlayer, player)
		f.cancel()
	}
}

func (f *liveStart) wait(ctx context.Context, req frontend.PlanRequest, stream frontend.StreamRequest) liveAnswer {
	press, cancel := context.WithCancel(ctx)
	defer cancel()
	p := livePress{press, frontend.SessionAccess{Viewer: req.Viewer, Device: req.Device, Protocol: req.Protocol}, stream, make(chan liveAnswer)}
	for next := f.next; ; {
		select {
		case next <- p:
			next = nil // the opening has answered, checking access
		case result := <-p.reply:
			return result
		case <-f.work.Done():
			return liveAnswer{err: context.Canceled}
		case <-press.Done():
			return liveAnswer{err: context.Cause(press)}
		}
	}
}

func (i *instance) channelStart(ctx context.Context, player livePlayer, req frontend.PlanRequest) *liveStart {
	starts := &i.liveStarts
	starts.mu.Lock()
	defer starts.mu.Unlock()
	// planLive rejects a request that forbids conversion before opening.
	tune := req.Channel != "" && (req.Intent.AllowTranscoding == nil || *req.Intent.AllowTranscoding)
	if old := starts.byPlayer[player]; old != nil {
		if tune && old.work.Err() == nil && req.Channel == old.channel && reflect.DeepEqual(old.caps, req.Caps) {
			old.waiters++
			return old
		}
		delete(starts.byPlayer, player)
		old.cancel()
	}
	if !tune {
		return nil // a film supersedes a pending tune too
	}
	work, cancel := context.WithCancel(context.WithoutCancel(ctx))
	f := &liveStart{channel: req.Channel, caps: req.Caps, cancel: cancel, next: make(chan livePress), work: work, waiters: 1}
	if starts.byPlayer == nil {
		starts.byPlayer = make(map[livePlayer]*liveStart)
	}
	// The instance tracks this goroutine through shutdown. There is no
	// background queue or budget; the original tune keeps its own limits.
	if !i.startBackground(func(life context.Context) {
		defer context.AfterFunc(life, cancel)()
		defer cancel()
		defer func() {
			starts.mu.Lock()
			if starts.byPlayer[player] == f {
				delete(starts.byPlayer, player)
			}
			starts.mu.Unlock()
		}()
		i.openChannel(player, req, f)
	}) {
		cancel()
		return f
	}
	starts.byPlayer[player] = f
	return f
}

func (i *instance) openChannel(player livePlayer, req frontend.PlanRequest, f *liveStart) {
	ctx := f.work
	finish := i.plays.begin()
	var result liveAnswer
	result.plan, result.err = i.host.Sessions.Plan(ctx, req)
	result.planned = time.Now()
	if result.err == nil && result.plan.Estimated {
		result.err = frontend.ErrNotAvailable
	}
	if result.err == nil {
		result.session, result.err = i.host.Sessions.Open(ctx, frontend.OpenRequest{Protocol: i.protocol, PlanID: result.plan.ID, Viewer: req.Viewer, Device: req.Device})
		if result.err == nil && result.session.ID == "" {
			result.err = frontend.ErrNotAvailable
		}
	}
	result.opened = time.Now()
	finish()
	// After the provider answers, allow one more app wait for Retry.
	// Only hand over a URL after checking the current press's access.
	claimed := false
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case <-time.After(liveAppWait):
			i.liveStarts.mu.Lock()
			i.liveStarts.dropIdleLocked(player, f)
			i.liveStarts.mu.Unlock()
		case p := <-f.next:
			answer := result
			if answer.err == nil {
				if p.stream.StartedDecision != nil {
					*p.stream.StartedDecision = answer.plan.Decision
				}
				answer.url, answer.err = i.host.Sessions.StartStream(p.ctx, p.access, answer.session.ID, p.stream)
			}
			if p.ctx.Err() != nil || ctx.Err() != nil {
				continue
			}
			select {
			case p.reply <- answer:
				claimed = claimed || answer.err == nil
			case <-p.ctx.Done():
			case <-ctx.Done():
			}
		}
	}
	if !claimed && result.session.ID != "" {
		_ = frontend.StopAfterRequest(ctx, func(cleanup context.Context) error {
			return i.host.Sessions.Stop(cleanup, frontend.SessionAccess{Viewer: req.Viewer, Device: req.Device, Protocol: i.protocol}, result.session.ID)
		})
	}
}
