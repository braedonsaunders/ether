package app

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/trakt"
)

// traktWatchlistFull reports whether the viewer's Trakt watchlist is marked
// full, for the viewer's own page.
func (a *App) traktWatchlistFull(ctx context.Context, userID int64) (bool, error) {
	if a.watchlist == nil {
		return false, nil
	}
	return a.watchlist.TraktWatchlistFull(ctx, userID)
}

func (a *App) traktAPI() admin.Trakt {
	if a.trakt == nil {
		return nil
	}
	return traktAdmin{client: a.trakt}
}

type traktAdmin struct {
	client *trakt.Client
}

func mapTraktStatus(st trakt.UserStatus) admin.TraktStatus {
	out := admin.TraktStatus{
		Configured: st.Configured,
		Connected:  st.Connected,
		Username:   st.Username,
		Status:     string(st.Status),
	}
	if p := st.Progress; p != nil {
		out.Progress = &admin.TraktProgressStatus{
			Direction: string(p.Direction), LastCheck: p.LastCheck, Imported: p.Imported,
			UnmatchedCount: p.UnmatchedCount, Unmatched: p.Unmatched, Checking: p.Checking, Failed: p.Failed,
		}
	}
	if st.Device != nil {
		out.Device = &admin.TraktDevice{
			UserCode:        st.Device.UserCode,
			VerificationURL: st.Device.VerificationURL,
			ExpiresAt:       st.Device.ExpiresAt,
			Interval:        st.Device.Interval,
		}
	}
	return out
}

func mapTraktErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, trakt.ErrNotConfigured):
		return admin.ErrTraktNotConfigured
	case errors.Is(err, trakt.ErrNoDeviceCode):
		return admin.ErrTraktNoDeviceCode
	default:
		return err
	}
}

func (t traktAdmin) Status(ctx context.Context, userID int64) (admin.TraktStatus, error) {
	st, err := t.client.UserStatus(ctx, userID)
	return mapTraktStatus(st), mapTraktErr(err)
}

func (t traktAdmin) StartDevice(ctx context.Context, userID int64) (admin.TraktStatus, error) {
	st, err := t.client.StartUserDevice(ctx, userID)
	return mapTraktStatus(st), mapTraktErr(err)
}

func (t traktAdmin) PollDevice(ctx context.Context, userID int64) (admin.TraktStatus, error) {
	st, err := t.client.PollUserDevice(ctx, userID)
	return mapTraktStatus(st), mapTraktErr(err)
}

func (t traktAdmin) Disconnect(ctx context.Context, userID int64) (admin.TraktStatus, error) {
	st, err := t.client.DisconnectUser(ctx, userID)
	return mapTraktStatus(st), mapTraktErr(err)
}

func (t traktAdmin) SetDirection(ctx context.Context, userID int64, direction string) (admin.TraktStatus, error) {
	if err := t.client.SetDirection(ctx, userID, trakt.Direction(direction)); err != nil {
		return admin.TraktStatus{}, mapTraktErr(err)
	}
	return t.Status(ctx, userID)
}

func (t traktAdmin) CheckProgress(ctx context.Context, userID int64) (admin.TraktStatus, error) {
	t.client.CheckProgress(userID, true)
	return t.Status(ctx, userID)
}

func (t traktAdmin) ProgressUnmatched(ctx context.Context, userID int64, offset int) ([]string, error) {
	return t.client.ProgressUnmatched(ctx, userID, offset)
}

func (a *App) traktPlaybackActivity(ctx context.Context, userID int64) map[core.RatingKey]time.Time {
	active := make(map[core.RatingKey]time.Time)
	if a.playback == nil {
		return active
	}
	for _, sessions := range [][]*core.PlaySession{a.playback.Sessions(), a.playback.RemoteSessions(ctx)} {
		for _, session := range sessions {
			if session.UserID != userID || session.PreparedOnly {
				continue
			}
			switch session.Liveness {
			case core.SessionLivenessPlaying, core.SessionLivenessPaused, core.SessionLivenessStarting:
				at := session.LastActive
				if at.Before(session.StartedAt) {
					at = session.StartedAt
				}
				if at.After(active[session.Key]) {
					active[session.Key] = at
				}
			}
		}
	}
	return active
}
