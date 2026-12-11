package stats

import (
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/store"
)

// ObservePlaybackFailure records terminal admission failures from all playback
// surfaces. Failures with a session already have their own viewing row.
func (s *Service) ObservePlaybackFailure(ctx context.Context, ev events.Envelope) {
	failure, err := events.DecodePayload[events.PlaybackSessionFailedPayload](ev)
	if err != nil || failure.SessionID != "" || failure.PlayID != "" || failure.Viewer.ID == 0 {
		return
	}
	problem := clampTimelineText(cmp.Or(failure.Reason, failure.Error))
	if problem == "" {
		return
	}
	key, _ := core.ParseRatingKey(failure.TitleKey)
	elapsed := max(int64(0), ev.OccurredAt.UnixMilli()-failure.RequestedAtMS)
	if failure.RequestedAtMS <= 0 {
		elapsed = 0
	}
	p := &core.PlaySession{
		UserID: failure.Viewer.ID, Username: cmp.Or(failure.Viewer.DisplayName, failure.Viewer.Username),
		Key: key, TitleName: failure.TitleName, ClientID: failure.Client.ID,
		Client: core.ClientCaps{
			ClientID: failure.Client.ID, Device: failure.Client.Name, Product: failure.Client.Product,
			Platform: failure.Client.Platform, Protocol: core.Protocol(failure.Client.Protocol),
		},
		StartedAt: ev.OccurredAt.Add(-time.Duration(elapsed) * time.Millisecond), LastActive: ev.OccurredAt,
		Experience: &core.PlayExperience{AttemptMS: &elapsed, StartFailure: problem},
	}
	// A burst of client retries shares an ID. Older events still use their own ID.
	p.ID = refusalRowPrefix + cmp.Or(ev.Meta.PlaybackAttemptID, ev.ID)
	if err := s.recordRefusal(ctx, *p, ev.OccurredAt, problem); err != nil {
		s.opts.Logger.Warn("record failed playback attempt", "err", err)
	}
}

const (
	refusalRowPrefix   = "refusal-"
	attemptSlotsPerDay = 64
	attemptRetention   = 30 * 24 * time.Hour
)

// Each viewer has a fixed set of diagnostic slots per UTC day. A device and
// title always pick the same slot that day, including on different nodes.
// Collisions keep one recent sample even if a client rotates devices or titles.
func attemptRowID(p *core.PlaySession, at time.Time) string {
	title := ""
	if p.Key == 0 {
		title = p.TitleName
	}
	key := fmt.Sprintf("%q/%q/%d/%q", p.Client.Protocol, cmp.Or(p.Client.ClientID, p.ClientID), p.Key, title)
	hash := sha256.Sum256([]byte(key))
	return fmt.Sprintf("attempt-%d-%s-%d", p.UserID, at.UTC().Format("2006-01-02"), int(hash[0])%attemptSlotsPerDay)
}

func (s *Service) writeAttempt(ctx context.Context, p *core.PlaySession, problem string) error {
	if unreportedInfuseRead(p) {
		return nil
	}
	now := s.opts.Now().UTC()
	attempt := *p
	attempt.ID = attemptRowID(p, now)
	return s.writePlayRecord(ctx, playRecord{p: attempt, at: now, ended: true, problem: problem})
}

// Refusals can arrive before or after the playback manager reports a
// failed session. Give both paths the same viewing and ordered writer.
func (s *Service) recordRefusal(ctx context.Context, p core.PlaySession, at time.Time, problem string) error {
	if unreportedInfuseRead(&p) || p.Experience == nil || p.Experience.AttemptMS == nil {
		return nil
	}
	if at.IsZero() {
		at = s.opts.Now().UTC()
	}
	if p.StartedAt.Before(s.opts.Now().Add(-attemptRetention)) {
		return nil
	}
	if !strings.HasPrefix(p.ID, refusalRowPrefix) {
		p.ID = refusalRowPrefix + p.ID
	}
	return s.recordViewing(ctx, &p, at, true, clampTimelineText(problem), true)
}

func (s *Service) recordAttempt(ctx context.Context, r playRecord, start time.Time, device, problem string) error {
	if start.Unix() < s.opts.Now().Add(-attemptRetention).Unix() {
		return nil
	}
	p := &r.p
	problem = cmp.Or(problem, clampTimelineText(p.Experience.StartFailure))
	_, err := s.db.ExecContext(ctx, `INSERT INTO stats_plays
		(id,user_id,rating_key,username,title,platform,device,decision,started,updated,ended,error,start_failed,remote,client_ip,attempt_ms)
		VALUES(?,?,?,?,?,?,?,'',?,?,?,?,1,?,?,?)
		ON CONFLICT(id) DO UPDATE SET rating_key=excluded.rating_key,username=excluded.username,title=excluded.title,
		platform=excluded.platform,device=excluded.device,started=CASE WHEN stats_plays.updated=excluded.updated AND excluded.attempt_ms=0 THEN stats_plays.started ELSE excluded.started END,updated=excluded.updated,
		ended=excluded.ended,error=excluded.error,remote=excluded.remote,client_ip=excluded.client_ip,
		attempt_ms=CASE WHEN stats_plays.updated=excluded.updated AND excluded.attempt_ms=0 THEN stats_plays.attempt_ms ELSE excluded.attempt_ms END
		WHERE stats_plays.attempt_ms IS NOT NULL AND stats_plays.updated<=excluded.updated`,
		p.ID, p.UserID, int64(p.Key), p.Username, p.TitleName, p.Client.Platform, device,
		start.Unix(), r.at.Unix(), r.at.Unix(), problem, store.BoolInt(p.Client.Remote), nullIP(p.Client.ClientIP), *p.Experience.AttemptMS)
	return err
}
