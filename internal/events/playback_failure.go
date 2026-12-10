package events

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/logredact"
)

// ReportablePlaybackFailure excludes background work and intermediate retry responses.
func ReportablePlaybackFailure(ctx context.Context, caps core.ClientCaps, err error) bool {
	return err != nil && !caps.NoPlaybackTelemetry && !core.IsBackgroundAnalysis(ctx) && !core.IsPlaybackProbe(ctx) &&
		!errors.Is(err, context.Canceled) &&
		!errors.Is(err, core.ErrPrepareSlow) && !errors.Is(err, core.ErrPreparing) &&
		!errors.Is(err, core.ErrDownloadQueued) && !errors.Is(err, core.ErrJobsBusy)
}

// SetPlaybackFailureReason describes the failure without exposing provider URLs or credentials.
func (p *PlaybackSessionFailedPayload) SetPlaybackFailureReason(err error, title *core.Title) {
	var pin *core.PinnedReleaseError
	var unreleased *core.UnreleasedError
	var limit *core.ServerStreamLimitError
	var viewerLimit *core.ViewerStreamLimitError
	var bedtime *core.ErrBedtime
	var providerLimit *core.ProviderConnectionCapError
	var audio *core.RequiredAudioLanguageError
	var indexers *core.IndexersPausedError
	p.ReasonCode, p.Reason = "playback_failed", cmp.Or(p.Error, "playback stopped unexpectedly")
	switch {
	case errors.As(err, &pin):
		p.ReasonCode, p.Reason = "pinned_release_failed", "pinned release couldn't play: "+logredact.Source(cmp.Or(pin.Reason, "the source could not be opened"))
	case errors.As(err, &unreleased):
		p.TitleName = cmp.Or(p.TitleName, unreleased.Title)
		p.ReasonCode, p.Reason = "unreleased", "not released yet"
		if !unreleased.Date.IsZero() {
			p.ReleaseDate = unreleased.Date.Format("2006-01-02")
			p.Reason = "not released until " + unreleased.Date.Format("2 Jan 2006")
			if unreleased.ExpectedDigital {
				p.Reason = "digital release expected on " + unreleased.Date.Format("2 Jan 2006")
			}
		} else if unreleased.ExpectedDigital {
			p.Reason = "the digital release date hasn't been confirmed"
		}
	case errors.Is(err, core.ErrUnreleased):
		p.ReasonCode, p.Reason = "unreleased", "not released yet"
		if title != nil && !title.Released.IsZero() {
			p.ReleaseDate = title.Released.Format("2006-01-02")
			p.Reason = "not released until " + title.Released.Format("2 Jan 2006")
		}
	case errors.Is(err, core.ErrContentRating):
		p.ReasonCode, p.Reason = "content_rating", "blocked by this viewer's content rating"
	case errors.Is(err, core.ErrPlaybackContentPolicy):
		p.ReasonCode, p.Reason = "content_policy", "this viewer can't play this title under their access rules"
	case errors.As(err, &bedtime):
		switch bedtime.Limit {
		case core.TimeLimitDailyWatch:
			p.ReasonCode, p.Reason = bedtime.Code(), "this viewer's daily watch time is used up"
		case core.TimeLimitItemsInARow:
			p.ReasonCode, p.Reason = bedtime.Code(), "this viewer reached their episodes-in-a-row limit"
		default:
			p.ReasonCode, p.Reason = "bedtime", "playback is blocked by this viewer's bedtime settings"
		}
	case errors.Is(err, core.ErrUnauthorized):
		p.ReasonCode, p.Reason = "access_denied", "this viewer isn't allowed to play here"
	case errors.As(err, &providerLimit):
		p.ReasonCode, p.Reason = "provider_stream_limit", logredact.Source(providerLimit.Error())
		if providerLimit.Max > 0 && providerLimit.InUse > 0 {
			p.Reason += fmt.Sprintf(" (%d of %d in use)", providerLimit.InUse, providerLimit.Max)
		}
	case errors.As(err, &viewerLimit):
		p.ReasonCode, p.Reason = "stream_limit", fmt.Sprintf("stream limit reached (%d of %d in use)", viewerLimit.InUse, viewerLimit.Limit)
	case errors.As(err, &limit) && limit.Limit > 0:
		p.ReasonCode, p.Reason = "stream_limit", fmt.Sprintf("server stream limit reached (%d of %d in use)", limit.Limit, limit.Limit)
	case errors.Is(err, core.ErrStreamLimit):
		p.ReasonCode, p.Reason = "stream_limit", "stream limit reached"
	case errors.Is(err, core.ErrVersionUnavailable):
		p.ReasonCode, p.Reason = "version_unavailable", "the selected version is no longer available"
	case errors.Is(err, core.ErrVideoTranscodingDisabled):
		p.ReasonCode, p.Reason = "video_conversion_off", "this device needs video conversion, which is turned off"
	case errors.As(err, &audio):
		p.ReasonCode, p.Reason = "required_audio_missing", logredact.Source(audio.Error())
	case errors.As(err, &indexers):
		p.ReasonCode, p.Reason = "search_paused", "release search is paused"
	case errors.Is(err, core.ErrArchiveUnstreamable):
		p.ReasonCode, p.Reason = "unsupported_archive", "the release uses an archive format Ether can't play"
	case errors.Is(err, core.ErrArticleMissing):
		p.ReasonCode, p.Reason = "source_missing", "part of the release is missing from the provider"
	case errors.Is(err, core.ErrArticleCorrupt):
		p.ReasonCode, p.Reason = "source_damaged", "part of the release is damaged"
	case errors.Is(err, core.ErrDebridAuth):
		p.ReasonCode, p.Reason = "provider_sign_in_failed", "the download provider rejected the server's sign-in"
	case errors.Is(err, context.DeadlineExceeded):
		p.ReasonCode, p.Reason = "timeout", "the source took too long to respond"
	case errors.Is(err, core.ErrSourceUnavailable):
		p.ReasonCode, p.Reason = "source_unavailable", "the media source is temporarily unavailable"
	case errors.Is(err, core.ErrNotAvailable):
		p.ReasonCode, p.Reason = "no_release", "no release found yet"
		if p.Error != "" && p.Error != core.ErrNotAvailable.Error() {
			p.ReasonCode, p.Reason = "release_unavailable", p.Error
		}
	case errors.Is(err, core.ErrNotFound):
		p.ReasonCode, p.Reason = "title_not_found", "the title could not be found"
	}
}

// PublishPlaybackAttemptFailure reports failures that occur before a session exists.
func (b *Bus) PublishPlaybackAttemptFailure(ctx context.Context, stage string, user *core.User, key core.RatingKey, title *core.Title, caps core.ClientCaps, err error, detail string) {
	if b == nil || user == nil || !ReportablePlaybackFailure(ctx, caps, err) {
		return
	}
	p := PlaybackSessionFailedPayload{Stage: stage, Error: strings.TrimSpace(logredact.Source(detail))}
	p.Viewer = PlaybackViewerContext{ID: user.ID, Username: user.Username, DisplayName: user.Title}
	p.Client = PlaybackClientContext{
		ID: caps.ClientID, Name: cmp.Or(caps.DeviceName, caps.Device), Product: caps.Product,
		Platform: caps.Platform, Protocol: string(caps.Protocol), Version: caps.Version,
	}
	if key != 0 {
		p.TitleKey = key.String()
	} else if title != nil {
		p.TitleKey = title.Title
	}
	if title != nil {
		p.TitleName, p.ShowTitle = title.Title, title.ShowTitle
		p.Season, p.Episode = title.Season, title.Episode
		if title.Type == core.TypeEpisode {
			p.MediaType = "episode"
		}
	}
	p.SetPlaybackFailureReason(err, title)
	_ = b.PublishTyped(EventPlaybackSessionFailed, p, WithCorrelation(Correlation{
		ViewerID: user.ID, TitleID: p.TitleKey, DeviceID: caps.ClientID,
	}))
}
