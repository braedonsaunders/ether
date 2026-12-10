package app

import (
	"context"
	"crypto/rand"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/safety"
)

// limitTick is how often the server clock checks viewers' time limits:
// counting watch time, warning playing streams and stopping them.
const limitTick = 15 * time.Second

// runViewerLimits enforces viewers' time limits and paused-stream stops on
// this node's streams.
// Every node runs it for its own streams, so warnings and stops reach the
// node that serves the stream; notices are claimed in the shared database,
// so a restart or another node does not repeat them.
func (a *App) runViewerLimits(ctx context.Context) {
	if a == nil || a.safety == nil || a.users == nil {
		return
	}
	t := time.NewTicker(limitTick)
	defer t.Stop()
	last := time.Now()
	var pruned time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			from := last
			// A stalled tick (a suspended host, a long pause) counts as one
			// tick: time the server did not see playing is not watch time.
			if now.Sub(from) > 2*limitTick {
				from = now.Add(-limitTick)
			}
			last = now
			a.enforceViewerLimits(ctx, from, now)
			if now.Sub(pruned) > time.Hour {
				_ = a.safety.PruneLimitNotices(ctx, now.Add(-48*time.Hour))
				pruned = now
			}
		}
	}
}

// enforceViewerLimits runs one tick over this node's visible streams.
func (a *App) enforceViewerLimits(ctx context.Context, from, now time.Time) {
	byViewer := map[int64][]safety.LimitStream{}
	for _, s := range (ownerPlayback{Playback: a.playback, app: a}).localSessions() {
		if s == nil || s.UserID <= 0 || s.PreparedOnly || liveProgrammeSource(s) {
			continue
		}
		key := s.Key
		if s.LiveChannel != nil {
			key = 0 // Live TV counts watch time, not episodes
		}
		var pausedFor time.Duration
		if s.ViewerState == "paused" && !s.PausedAt.IsZero() && now.After(s.PausedAt) {
			pausedFor = now.Sub(s.PausedAt)
		}
		byViewer[s.UserID] = append(byViewer[s.UserID], safety.LimitStream{ID: s.ID, Key: key, Playing: core.SessionActiveStream(s), PausedFor: pausedFor})
	}
	for viewerID, streams := range byViewer {
		u, err := a.users.ActiveUser(ctx, viewerID)
		if err != nil || u == nil || u.IsOwner {
			continue
		}
		actions, err := a.safety.EnforceLimits(ctx, u, a.safety.Get(viewerID), streams, from, now)
		if err != nil {
			if a.log != nil {
				a.log.Debug("viewer limits: tick failed", "viewer", viewerID, "err", err)
			}
			continue
		}
		for _, act := range actions {
			if act.Stop {
				a.stopForLimit(ctx, viewerID, act)
				continue
			}
			a.messagePlayback(ctx, act.StreamID, viewerID, 0, act.Message, "warning", false)
		}
	}
}

// stopForLimit stops the stream through the owner stop path, which hands
// the text to Plex as the termination reason, then shows it where the app
// can show one.
func (a *App) stopForLimit(ctx context.Context, viewerID int64, act safety.LimitAction) {
	a.stopThenMessage(ctx, act.StreamID, viewerID, 0, act.Message, "warning", func() error {
		return a.terminateSession(ctx, act.StreamID, "safety", act.Limit, act.Message)
	})
}

// stopMessageDelay lets a player leave its playback screen before a stop's
// reason arrives. Jellyfin Web closes an open dialog when playback stops
// (its way back out of the player), so a message sent first is never seen
// and the player stays on a black screen. Vela is the exception: it gets
// the reason just before the stop, so its ended event carries it.
const stopMessageDelay = 1500 * time.Millisecond

// stopThenMessage runs stop, then shows text, kept up until dismissed, on
// the sessions that were playing playID. It returns stop's error.
func (a *App) stopThenMessage(ctx context.Context, playID string, viewerID, actorID int64, text, kind string, stop func() error) error {
	text = strings.TrimSpace(text)
	var targets []frontend.Session
	if a != nil && a.frontends != nil && a.frontends.broker != nil {
		targets = a.frontends.broker.PlaybackSessions(playID)
	}
	var vela, later []frontend.Session
	for _, s := range targets {
		if s.Protocol == "vela" {
			vela = append(vela, s)
		} else {
			later = append(later, s)
		}
	}
	if text != "" && len(vela) > 0 {
		a.frontends.broker.MessageSessions(ctx, vela, actorID, text, true)
		a.alertViewer(viewerID, kind, text)
	}
	err := stop()
	if text == "" || len(later) == 0 {
		return err
	}
	time.AfterFunc(stopMessageDelay, func() {
		a.frontends.broker.MessageSessions(context.WithoutCancel(ctx), later, actorID, text, true)
	})
	return err
}

// messagePlayback shows text on one stream (a playback ID from owner
// Activity): a DisplayMessage in Jellyfin and Emby, a display_message in
// Silo, and an in-app alert in Vela. Plex apps cannot show it. actorID is
// the owner sending it, 0 for the server. sticky keeps it up until dismissed
// (a stop's reason); otherwise Jellyfin and Emby show a brief toast. It
// returns the streams reached.
func (a *App) messagePlayback(ctx context.Context, playID string, viewerID, actorID int64, text, kind string, sticky bool) []frontend.Session {
	text = strings.TrimSpace(text)
	if a == nil || text == "" || a.frontends == nil || a.frontends.broker == nil {
		return nil
	}
	reached := a.frontends.broker.MessagePlaybackSticky(ctx, playID, actorID, text, sticky)
	for _, s := range reached {
		if s.Protocol == "vela" {
			a.alertViewer(viewerID, kind, text)
			break
		}
	}
	return reached
}

// Vela's plain toast shows one title line and two body lines.
const viewerAlertBody = 160

// alertViewer sends a viewer-scoped in-app alert: Vela 0.2.62 and later
// show it as a plain toast over any page and in the player. It carries no
// live event, so no plugin surface draws it and spoiler-free viewers get
// it too. kind is "message" or "warning".
func (a *App) alertViewer(viewerID int64, kind, text string) bool {
	if a == nil || a.liveEvents == nil || viewerID <= 0 {
		return false
	}
	text = alertBody(text)
	if text == "" {
		return false
	}
	title := "Ether"
	if a.cfg != nil {
		if name := strings.TrimSpace(a.cfg.Read().Server.FriendlyName); name != "" {
			title = name
		}
	}
	alert := core.LiveEventAlert{ID: kind + ":" + rand.Text(), Kind: kind, Title: title, Body: text, At: time.Now().UTC().Format(time.RFC3339)}
	return a.liveEvents.AlertDeliverer().PublishAlert(viewerID, alert) > 0
}

// alertBody fits text to a plain toast: one line, at most viewerAlertBody
// characters, cut with an ellipsis.
func alertBody(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if utf8.RuneCountInString(text) > viewerAlertBody {
		runes := []rune(text)
		text = strings.TrimSpace(string(runes[:viewerAlertBody-1])) + "…"
	}
	return text
}
