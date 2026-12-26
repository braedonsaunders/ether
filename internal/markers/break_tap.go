package markers

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("markers_breaks", 3, `CREATE TABLE markers_breaks_observed(release_key TEXT NOT NULL,version INTEGER NOT NULL,duration_ms INTEGER NOT NULL,points TEXT NOT NULL,updated_at INTEGER NOT NULL,PRIMARY KEY(release_key,version));`)
}

// PlaybackBreakInput binds playout observations to the same immutable release
// key, without performing source reads or resolving media.
func PlaybackBreakInput(ps *core.PlaySession) BreakInput {
	if ps == nil || ps.Source == nil {
		return BreakInput{}
	}
	info := ps.Info
	info.Size = ps.Source.Size()
	id := ps.Source.ReleaseID()
	payload := ""
	if ps.Resolution != nil {
		id = ps.Resolution.Release.ID
		payload = fmt.Sprintf("%x", sha256.Sum256(ps.Resolution.NZB))
	}
	revision := core.SourceRevision(ps)
	return BreakInput{Key: ps.Key, ReleaseID: id, Revision: revision, Info: info, ReleaseKey: fmt.Sprintf("%s:%s:%d", revision, payload, info.Duration.Milliseconds())}
}

// BreakTap samples already decoded limited-range Y and signed little-endian PCM.
// It performs no I/O, buffering of media or extra decode.
// Every frame samples <=2304 luma values plus its cheap audio RMS envelope.
// Only verified positive points survive a partial viewing.
type BreakTap struct {
	signals                  breakSignals
	blackStart, silenceStart time.Duration
	last                     time.Duration
	started                  bool
	duration                 time.Duration
}

func NewBreakTap(duration time.Duration) *BreakTap {
	return &BreakTap{blackStart: -1, silenceStart: -1, duration: duration}
}
func (t *BreakTap) Frame(at, span time.Duration, y, pcm []byte, width, height int) {
	if width < 1 || height < 1 || len(y) < width*height || span <= 0 {
		return
	}
	start, end := at, at+span
	if t.started && (start < t.last-time.Millisecond || start-t.last > 150*time.Millisecond) {
		t.blackStart = -1
		t.silenceStart = -1
	}
	t.started = true
	dark, total := 0, 0
	for row := 0; row < height; row += max(1, (height+35)/36) {
		for col := 0; col < width; col += max(1, (width+63)/64) {
			total++
			if y[row*width+col] <= 34 {
				dark++
			}
		}
	}
	black := dark*100 >= total*98
	if black && t.blackStart < 0 {
		t.blackStart = start
	}
	if !black && t.blackStart >= 0 {
		t.signals.black = append(t.signals.black, breakRun{t.blackStart.Seconds(), start.Seconds()})
		t.blackStart = -1
	}
	var sum int64
	count := 0
	for n := 0; n+1 < len(pcm); n += 2 {
		v := int64(int16(binary.LittleEndian.Uint16(pcm[n:])))
		sum += v * v
		count++
	}
	silent := count > 0 && sum/int64(count) <= 33955
	if silent && t.silenceStart < 0 {
		t.silenceStart = start
	}
	if !silent && t.silenceStart >= 0 {
		t.signals.silent = append(t.signals.silent, breakRun{t.silenceStart.Seconds(), start.Seconds()})
		t.silenceStart = -1
	}
	t.last = end
}
func (t *BreakTap) Points() []BreakPoint {
	signals := t.signals

	if t.silenceStart >= 0 {
		signals.silent = append(append([]breakRun(nil), signals.silent...), breakRun{t.silenceStart.Seconds(), t.last.Seconds()})
	}
	return combineBreakSignals(signals, t.duration)
}

// ObservePoints merges what one airing showed with what earlier ones did.
func (a *BreakStore) ObservePoints(ctx context.Context, in BreakInput, points []BreakPoint) error {
	if in.Revision == "" || in.ReleaseKey == "" || in.Info.Estimated || in.Info.Duration <= 0 || len(points) == 0 {
		return nil
	}
	tx, err := a.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `INSERT INTO markers_breaks_observed VALUES(?,?,?,?,?) ON CONFLICT(release_key,version) DO UPDATE SET updated_at=excluded.updated_at`, in.ReleaseKey, breakVersion, in.Info.Duration.Milliseconds(), "[]", time.Now().Unix())
	if err != nil {
		return err
	}
	var raw string
	if err = tx.QueryRowContext(ctx, `SELECT points FROM markers_breaks_observed WHERE release_key=? AND version=?`, in.ReleaseKey, breakVersion).Scan(&raw); err != nil {
		return err
	}
	var prior []BreakPoint
	if err = json.Unmarshal([]byte(raw), &prior); err != nil {
		return err
	}
	merged := normalizeBreakPoints(append(prior, points...), in.Info.Duration.Milliseconds())
	b, err := json.Marshal(merged)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE markers_breaks_observed SET points=? WHERE release_key=? AND version=?`, string(b), in.ReleaseKey, breakVersion)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// CachedBreakPoints returns what is known of a release: from its airings, and from the
// analyses that earlier versions made.
func (a *BreakStore) CachedBreakPoints(ctx context.Context, in BreakInput) ([]BreakPoint, error) {
	rows, err := a.DB.QueryContext(ctx, `SELECT points FROM markers_breaks_cache WHERE release_key=? AND version=? AND duration_ms=? UNION ALL SELECT points FROM markers_breaks_observed WHERE release_key=? AND version=? AND duration_ms=?`, in.ReleaseKey, breakVersion, in.Info.Duration.Milliseconds(), in.ReleaseKey, breakVersion, in.Info.Duration.Milliseconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var points []BreakPoint
	for rows.Next() {
		var raw string
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		var saved []BreakPoint
		if err = json.Unmarshal([]byte(raw), &saved); err != nil {
			return nil, err
		}
		points = append(points, saved...)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return normalizeBreakPoints(points, in.Info.Duration.Milliseconds()), nil
}
