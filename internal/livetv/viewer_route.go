package livetv

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A routed session has a version 8 UUID with a worker hint and 74 random
// bits. Native players require UUIDs. The hint only locates a server. The
// private connection authenticates the boot and the worker checks the viewer.
func ViewerRoute(node, boot string) string {
	sum := sha256.Sum256([]byte(node + "\x00" + boot))
	return hex.EncodeToString(sum[:6])
}

func SessionRoute(id string) string {
	if len(id) != 36 || id[14] != '8' || id[23] != '-' {
		return ""
	}
	return id[24:]
}

type viewerRouteKey struct{}

type viewerRoute struct {
	tag       string
	checked   bool
	committed func(context.Context, int64, core.ClientCaps, time.Time)
}

// WithViewerRoute marks viewer tunes in a cluster using private delivery.
// The public server has already applied its upload cap to forwarded tunes.
func WithViewerRoute(ctx context.Context, tag string, checked bool, committed func(context.Context, int64, core.ClientCaps, time.Time)) context.Context {
	return context.WithValue(ctx, viewerRouteKey{}, viewerRoute{tag, checked, committed})
}

func uploadChecked(ctx context.Context) bool {
	route, _ := ctx.Value(viewerRouteKey{}).(viewerRoute)
	return route.checked
}

func viewerSessionID(ctx context.Context) string {
	id := liveSessionID()
	if r, ok := ctx.Value(viewerRouteKey{}).(viewerRoute); ok && len(r.tag) == 12 {
		return id[:14] + "8" + id[15:24] + r.tag
	}
	return id
}

// RoutedViewerIDs is the local share of the cluster stream count.
// A parked viewer or DVR job does not add a viewing session.
func (s *Service) RoutedViewerIDs() map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids map[string]bool
	for id, ss := range s.sessions {
		if SessionRoute(id) != "" && ss.recorder == nil && !ss.parked() {
			if ids == nil {
				ids = map[string]bool{}
			}
			ids[id] = true
		}
	}
	return ids
}

func (s *Service) HasRoutedViewer() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range s.sessions {
		if SessionRoute(id) != "" {
			return true
		}
	}
	return false
}

// Plex also sends numeric subscription keys. Independent worker counters
// can give a viewer the same key twice. Keep routed keys below the DVR range.
func subscriptionID(id string, local int64) int64 {
	if SessionRoute(id) == "" {
		return local
	}
	sum := sha256.Sum256([]byte(id))
	return 1<<50 | int64(binary.BigEndian.Uint64(sum[:8])&((1<<50)-1))
}

// KeepsLiveInput reports whether this server already serves the channel
// (including a recording), or holds the only line it could use. Admission
// here can share the input, replace a device or explain why the line is busy.
func (s *Service) KeepsLiveInput(ctx context.Context, id string) bool {
	if id == "" {
		return false
	}
	s.mu.Lock()
	sessions := make([]*session, 0, len(s.sessions))
	for _, ss := range s.sessions {
		if ss.info.Channel.ID == id && !ss.parked() {
			s.mu.Unlock()
			return true
		}
		sessions = append(sessions, ss)
	}
	s.mu.Unlock()
	taps := &s.inputRelay.taps
	if len(sessions) == 0 {
		taps.mu.Lock()
		kept := len(taps.kept) > 0
		taps.mu.Unlock()
		if !kept {
			return false
		}
	}
	ch, err := s.Channel(ctx, id)
	if err != nil {
		return false
	}
	source := lineAccount(ch)
	if source == "" || s.sourceConnectionLimit(ctx, source) != 1 {
		return false
	}
	for _, ss := range sessions {
		ss.mu.Lock()
		holds := ss.holdsAccountLocked(source)
		ss.mu.Unlock()
		if holds {
			return true
		}
	}
	taps.mu.Lock()
	defer taps.mu.Unlock()
	return len(taps.kept[source]) != 0
}

// LiveInputHints identifies channels and accounts that could share a line.
// No viewer or provider credentials are included in the heartbeat.
func (s *Service) LiveInputHints() []string {
	var hints []string
	s.mu.Lock()
	for _, ss := range s.sessions {
		if !ss.parked() {
			ch := ss.info.Channel
			hints = append(hints, ViewerRoute("channel", ch.ID))
			for _, account := range channelAccounts(ch) {
				hints = append(hints, ViewerRoute("account", account))
			}
		}
	}
	s.mu.Unlock()
	taps := &s.inputRelay.taps
	taps.mu.Lock()
	for account := range taps.kept {
		hints = append(hints, ViewerRoute("account", account))
	}
	taps.mu.Unlock()
	return hints
}

func (s *Service) SingleLineHint(ctx context.Context, id string) string {
	if ch, err := s.Channel(ctx, id); err == nil {
		if account := lineAccount(ch); account != "" && s.sourceConnectionLimit(ctx, account) == 1 {
			return ViewerRoute("account", account)
		}
	}
	return ""
}

// ReplacesViewer applies the same switch rules on the ingress and on
// the server that owns the provider line.
func ReplacesViewer(oldUser int64, old core.ClientCaps, before time.Time, user int64, caps core.ClientCaps, pressed time.Time) bool {
	return !caps.GuidePreview && caps.ClientID != "" && !lookAlike(caps) && before.Before(pressed) && switchConflicts(oldUser, old, user, caps)
}

// EndPrevious checks the exact session again on its own server. A stale
// registry row must never stop another device, a recording or a newer tune.
func (s *Service) EndPrevious(id string, user int64, caps core.ClientCaps, pressed time.Time) bool {
	s.mu.Lock()
	ss := s.sessions[id]
	if ss == nil || ss.recorder != nil || !ReplacesViewer(ss.info.UserID, ss.caps, ss.pressed, user, caps, pressed) {
		s.mu.Unlock()
		return false
	}
	delete(s.sessions, id)
	s.mu.Unlock()
	s.closeReplaced(ss)
	s.notifySessionsChanged()
	return true
}

// ReleaseLine ends what this device watches here on a line of account, for the server
// that opens its next channel. Without an account it is that of channel.
func (s *Service) ReleaseLine(ctx context.Context, channel, account string, user int64, caps core.ClientCaps, pressed time.Time) (released bool) {
	if account == "" {
		ch, err := s.Channel(ctx, channel)
		if err != nil {
			return false
		}
		if account = lineAccount(ch); account == "" {
			return false
		}
	}
	s.mu.Lock()
	var previous []*session
	for _, ss := range s.sessions {
		if ss.recorder == nil && switchConflicts(ss.info.UserID, ss.caps, user, caps) {
			previous = append(previous, ss)
		}
	}
	s.mu.Unlock()
	for _, ss := range previous {
		ss.mu.Lock()
		holds := ss.holdsAccountLocked(account)
		ss.mu.Unlock()
		if holds && s.EndPrevious(ss.info.ID, user, caps, pressed) {
			released = true
		}
	}
	if released {
		s.inputRelay.taps.endSpares(ctx, account)
	}
	return released
}
