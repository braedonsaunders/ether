package sessions

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/state"
)

// Only an authenticated update from the admitted device can use retained
// authority. Stops, source changes and durable Silo receipts keep their
// normal ordering and confirmation.
func (b *Broker) queueFilmProgress(ctx context.Context, a frontend.SessionAccess, id string, t frontend.Timeline) (bool, error) {
	store := b.deps.Plays
	if store == nil || !store.Slow() || a.Owner || a.Viewer == nil || a.Device.ID == "" || t.Started || t.SuppressWatch || t.SourceError || t.DecoderError || ctx.Value(sampleReportKey{}) != nil || (t.State != "playing" && t.State != "paused") {
		return false, nil
	}
	q, ok := b.deps.Progress.(interface {
		QueueProgress(context.Context, int64, core.RatingKey, time.Duration, time.Duration, string) error
	})
	if !ok {
		return false, nil
	}
	b.mu.Lock()
	s := b.sessions[id]
	if s == nil || s.playRecord.Epoch == 0 || s.outgoing || s.queued || s.live || s.public.Item.Kind() == core.KindExtra {
		b.mu.Unlock()
		return false, nil
	}
	public, record, playback := s.public, s.playRecord, s.playbackID
	b.mu.Unlock()
	if public.ViewerID != a.Viewer.ID || public.Device.ID != a.Device.ID || public.Protocol != a.Protocol || a.Item != 0 && a.Item != public.Item || t.PlaybackID != "" && t.PlaybackID != id && t.PlaybackID != playback {
		return true, core.ErrUnauthorized
	}
	if !store.Readable(ctx, record) {
		return true, core.ErrNotAvailable
	}
	if public.Media != nil && public.Media.Duration > 0 && !public.Media.Estimated {
		t.Duration = public.Media.Duration
	}
	ctx = state.WithOrigin(ctx, state.Origin{Surface: a.Protocol, SessionID: id, ClientID: a.Device.ID})
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sessions[id] != s || s.playRecord.Epoch != record.Epoch || store.Lost(record) {
		return true, core.ErrNotAvailable
	}
	if t.Sequence != 0 && t.Sequence <= s.sequence {
		return true, nil
	}
	if err := q.QueueProgress(ctx, public.ViewerID, public.Item, t.Position, t.Duration, t.State); err != nil {
		return true, err
	}
	if t.Sequence != 0 {
		s.sequence = t.Sequence
	}
	pos := t.Position
	s.originalPosition = &pos
	return true, nil
}
