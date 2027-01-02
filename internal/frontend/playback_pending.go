package frontend

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
	"golang.org/x/text/language"
)

// PlayOptions identifies a new choice even before probing maps the tracks
// from a player's menu to stream indices in the opened file.
type PlayOptions struct {
	TrackSelection
	DirectPlay, DirectStream, BurnSubtitles bool
}

type playOptionsKey struct{}

func WithPlayTracks(ctx context.Context, tracks TrackSelection, opts DecideOptions) context.Context {
	return context.WithValue(ctx, playOptionsKey{}, playOptions(tracks, opts))
}

func playOptions(tracks TrackSelection, opts DecideOptions) PlayOptions {
	return PlayOptions{TrackSelection: tracks, DirectPlay: opts.DirectPlay, DirectStream: opts.DirectStream, BurnSubtitles: opts.BurnSubtitles}
}

func PlayOptionsFrom(ctx context.Context) (PlayOptions, bool) {
	if opts, ok := ctx.Value(playOptionsKey{}).(PlayOptions); ok {
		return opts, true
	}
	selection, ok := core.PlaybackSourceDecision(ctx)
	opts := selection.Options
	return playOptions(TrackSelection{Audio: opts.AudioStream, Subtitle: opts.SubtitleStream}, opts), ok
}

// RememberedPrepareError is a final refusal already held by the source
// manager. An adapter must not extend its lifetime in a session binding.
type RememberedPrepareError struct {
	Cause    error
	Repeated bool
}

func (e *RememberedPrepareError) Error() string { return e.Cause.Error() }
func (e *RememberedPrepareError) Unwrap() error { return e.Cause }

var playbackPendingText = [...]string{
	"Getting playback ready…",
	"Wiedergabe wird vorbereitet…",
	"Preparando la reproducción…",
	"Préparation de la lecture…",
	"Preparazione della riproduzione…",
	"再生を準備中…",
	"재생을 준비하는 중…",
	"Afspelen wordt voorbereid…",
	"Gjør klart for avspilling…",
	"Przygotowywanie odtwarzania…",
	"Preparando a reprodução…",
	"Подготовка к воспроизведению…",
	"Förbereder uppspelning…",
	"Oynatma hazırlanıyor…",
	"Підготовка до відтворення…",
	"正在准备播放…",
	"正在準備播放…",
	"Gør klar til afspilning…",
	"Valmistellaan toistoa…",
	"Připravuje se přehrávání…",
}

// PlaybackPending describes a retryable media open while a source is being
// found, downloaded or prepared for playback.
func PlaybackPending(err error, languages ...string) (code, message string, seconds int) {
	queued := errors.Is(err, core.ErrDownloadQueued)
	gettingReady := errors.Is(err, core.ErrPrepareSlow)
	switch {
	case queued, errors.Is(err, core.ErrPreparing):
		code, seconds = "preparing", core.PreparingRetrySeconds(err, 5)
	case gettingReady:
		// HTTP Retry-After carries whole seconds.
		code, seconds = "preparation_pending", 1
	case errors.Is(err, core.ErrPlayPending):
		return SessionServerGoneCode, core.ErrSessionOwnerGone.Error(), 2
	case errors.Is(err, core.ErrEncoderPending):
		return "encoder_pending", "Waiting for the previous stream to stop…", 1
	default:
		return "", "", 0
	}
	var override interface{ PlaybackPendingCode() string }
	if errors.As(err, &override) {
		code = override.PlaybackPendingCode()
	}
	_, locale := language.MatchStrings(playbackErrorLocaleMatcher, languages...)
	return code, playbackPendingText[locale], seconds
}

// SetPlaybackRetry sets the media retry headers without choosing a response body.
func SetPlaybackRetry(w http.ResponseWriter, code string, seconds int) {
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	w.Header().Set("X-Ether-Media-Error", code)
	w.Header().Set("Cache-Control", "no-store")
}

func WritePlaybackPending(w http.ResponseWriter, err error, languages ...string) bool {
	code, msg, seconds := PlaybackPending(err, languages...)
	if seconds == 0 {
		return false
	}
	SetPlaybackRetry(w, code, seconds)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusServiceUnavailable)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": msg}})
	return true
}

// SessionServerGoneCode names a playback whose server does not answer now.
const SessionServerGoneCode = "session_server_unavailable"

// SetSessionServerGone sets the headers of the 503 for a playback whose server
// does not answer: it may only be restarting, so the app can ask again.
func SetSessionServerGone(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Retry-After", "2")
	w.Header().Set("X-Ether-Media-Error", SessionServerGoneCode)
}
