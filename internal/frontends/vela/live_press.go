package vela

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// livePress is a start of a channel that is still under way.
type livePress struct {
	channel string
	at      time.Time // when the request came in
	real    bool      // the viewer pressed it: no preview in the guide, nothing opened ahead
	cancel  context.CancelFunc
}

// livePressTarget is what a start of playback says of the channel it wants.
type livePressTarget struct {
	ChannelID      string
	GuidePreview   bool
	IdempotencyKey string
	Multiview      *multiviewPlaybackRequest
	catchUpTarget
}

// pressLive notes a start of a channel and ends those of other channels that the device
// pressed before it, whichever of them had to wait longer for the database. A start goes on
// when its connection breaks, so that the app finds it again, and nobody else would tell
// that the viewer has pressed on. The tiles of a multiview play side by side, and a preview
// in the guide ends no real start.
func (i *instance) pressLive(ctx context.Context, device string, target livePressTarget) (context.Context, func()) {
	if target.Multiview != nil {
		return ctx, func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	press := &livePress{channel: target.ChannelID, cancel: cancel, at: frontend.Pressed(ctx, time.Now()),
		real: !target.GuidePreview && !strings.HasPrefix(target.IdempotencyKey, "tune-")}
	i.replayMu.Lock()
	defer i.replayMu.Unlock()
	for _, other := range i.livePresses[device] {
		if other.channel == press.channel {
			continue
		}
		if other.real && other.at.After(press.at) {
			press.cancel()
		} else if press.real {
			other.cancel()
		}
	}
	if i.livePresses == nil {
		i.livePresses = map[string][]*livePress{}
	}
	i.livePresses[device] = append(i.livePresses[device], press)
	return ctx, func() {
		cancel()
		i.replayMu.Lock()
		defer i.replayMu.Unlock()
		if left := slices.DeleteFunc(i.livePresses[device], func(p *livePress) bool { return p == press }); len(left) > 0 {
			i.livePresses[device] = left
		} else {
			delete(i.livePresses, device)
		}
	}
}
