// Package loudness answers how loud a music item is and where it starts, ends and
// fades, so a client can level playback (ReplayGain 2.0) and time crossfades. Items
// were measured by reading them once more after a play, which asked their provider for
// the whole file for nobody. No new measurement is made; the stored ones still help.
package loudness

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("loudness", 1, `
CREATE TABLE loudness_sources (
	rating_key        INTEGER NOT NULL,
	source            TEXT    NOT NULL,
	lufs              REAL    NOT NULL,
	peak_dbfs         REAL    NOT NULL,
	start_ms          INTEGER NOT NULL,
	end_ms            INTEGER NOT NULL,
	fade_in_end_ms    INTEGER NOT NULL,
	fade_out_start_ms INTEGER NOT NULL,
	duration_ms       INTEGER NOT NULL,
	measured_at       INTEGER NOT NULL,
	PRIMARY KEY (rating_key, source)
);
CREATE TABLE loudness_albums (
	parent_key  INTEGER PRIMARY KEY,
	lufs        REAL    NOT NULL,
	peak_dbfs   REAL    NOT NULL,
	tracks      INTEGER NOT NULL,
	measured_at INTEGER NOT NULL
);`)
	// Watched films are no longer measured; their table stays, unused.
	store.Register("loudness", 2, `
CREATE TABLE loudness_video_tracks (
	rating_key INTEGER NOT NULL,
	source TEXT NOT NULL,
	stream_index INTEGER NOT NULL,
	lufs REAL NOT NULL,
	peak_dbtp REAL NOT NULL,
	range_lu REAL NOT NULL,
	threshold_lufs REAL NOT NULL,
	PRIMARY KEY (rating_key, source, stream_index)
);`)
	store.Register("loudness", 3, `
CREATE TABLE loudness_active_sources (
	rating_key INTEGER PRIMARY KEY,
	source TEXT NOT NULL
);
ALTER TABLE loudness_albums ADD COLUMN measurement_set TEXT NOT NULL DEFAULT '';`)
	store.Register("loudness", 4, `
ALTER TABLE loudness_video_tracks ADD COLUMN is_default INTEGER NOT NULL DEFAULT 0;
ALTER TABLE loudness_video_tracks ADD COLUMN measured_at BIGINT NOT NULL DEFAULT 0;`)
}

// AlbumOf names an item's album (its parent) and every playable sibling in it,
// itself included; ok is false for items outside an album.
type AlbumOf func(ctx context.Context, key core.RatingKey) (parent core.RatingKey, tracks []core.RatingKey, ok bool)

// Options configure a Service.
type Options struct {
	DB      *sql.DB
	AlbumOf AlbumOf
	Logger  *slog.Logger
}

// Service answers the stored measurements in batches.
type Service struct{ o Options }

func New(o Options) *Service {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return &Service{o: o}
}

// Result is one source's measurement.
type Result struct {
	LUFS           float64 // integrated loudness
	PeakDBFS       float64 // true peak
	StartMs        int64   // first non-silent moment
	EndMs          int64   // last non-silent moment
	FadeInEndMs    int64
	FadeOutStartMs int64
	DurationMs     int64
}

// ReferenceLUFS is the ReplayGain 2.0 target loudness.
const ReferenceLUFS = -18.0

// GainDB is the ReplayGain 2.0 gain for this loudness.
func (r Result) GainDB() float64 { return round1(ReferenceLUFS - r.LUFS) }

// PeakLinear is the true peak as a linear amplitude (1.0 = 0 dBTP).
func (r Result) PeakLinear() float64 {
	return math.Round(math.Pow(10, r.PeakDBFS/20)*10000) / 10000
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }

// ObserveSource records the copy playback opened, including unmeasured copies.
func (s *Service) ObserveSource(ctx context.Context, key core.RatingKey, media *frontend.KindMedia) {
	if s == nil || s.o.DB == nil || !key.IsPluginKey() || !audioMedia(media) {
		return
	}
	if err := s.observeSource(ctx, key, mediaSource(key, media).ID()); err != nil {
		s.o.Logger.Debug("loudness: could not record source", "key", key, "err", err)
	}
}

func (s *Service) observeSource(ctx context.Context, key core.RatingKey, source string) error {
	_, err := s.o.DB.ExecContext(ctx, `INSERT INTO loudness_active_sources(rating_key, source) VALUES(?, ?)
		ON CONFLICT(rating_key) DO UPDATE SET source = excluded.source
		WHERE loudness_active_sources.source <> excluded.source`, int64(key), source)
	return err
}

func audioMedia(media *frontend.KindMedia) bool {
	return media != nil && media.Size > 0 && strings.HasPrefix(strings.ToLower(media.MIME), "audio/")
}

func mediaSource(key core.RatingKey, media *frontend.KindMedia) frontend.AudioSource {
	release := media.Release.ID
	if release == "" {
		release = "kind:" + key.String()
	}
	return frontend.AudioSource{Size: media.Size, ReleaseID: release}
}

type measurement struct {
	Result
	source string
}

const measurementColumns = "m.source, m.lufs, m.peak_dbfs, m.start_ms, m.end_ms, m.fade_in_end_ms, m.fade_out_start_ms, m.duration_ms"

func (m *measurement) scanArgs() []any {
	return []any{&m.source, &m.LUFS, &m.PeakDBFS, &m.StartMs, &m.EndMs, &m.FadeInEndMs, &m.FadeOutStartMs, &m.DurationMs}
}

func (s *Service) forSource(ctx context.Context, key core.RatingKey, source string) (measurement, error) {
	var m measurement
	err := s.o.DB.QueryRowContext(ctx, `SELECT `+measurementColumns+` FROM loudness_sources m
		WHERE m.rating_key = ? AND m.source = ?`, int64(key), source).Scan(m.scanArgs()...)
	return m, err
}

func (s *Service) activeMeasurements(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]measurement, error) {
	out := make(map[core.RatingKey]measurement, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	args := make([]any, len(keys))
	for i, k := range keys {
		args[i] = int64(k)
	}
	rows, err := s.o.DB.QueryContext(ctx, `SELECT a.rating_key, `+measurementColumns+`
		FROM loudness_active_sources a JOIN loudness_sources m ON m.rating_key = a.rating_key AND m.source = a.source
		WHERE a.rating_key IN (`+strings.Repeat("?,", len(args)-1)+`?)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key int64
		var m measurement
		if err := rows.Scan(append([]any{&key}, m.scanArgs()...)...); err != nil {
			return nil, err
		}
		out[core.RatingKey(key)] = m
	}
	return out, rows.Err()
}

type albumMeasurements struct {
	parent core.RatingKey
	tracks map[core.RatingKey]measurement
	set    string
}

func (s *Service) albumMeasurements(ctx context.Context, key core.RatingKey) (albumMeasurements, error) {
	if s.o.AlbumOf == nil {
		return albumMeasurements{}, nil
	}
	parent, keys, ok := s.o.AlbumOf(ctx, key)
	if !ok || parent == 0 || len(keys) == 0 {
		return albumMeasurements{}, nil
	}
	tracks, err := s.activeMeasurements(ctx, keys)
	if err != nil || len(tracks) != len(keys) {
		return albumMeasurements{}, err
	}
	h := sha256.New()
	for _, k := range slices.Sorted(slices.Values(keys)) {
		// A measurement is immutable for this key and source.
		fmt.Fprintf(h, "%d %q\n", k, tracks[k].source)
	}
	return albumMeasurements{parent: parent, tracks: tracks, set: fmt.Sprintf("%x", h.Sum(nil))}, nil
}

// PageLoudness reads active measurements by key. It checks each represented
// album once, using its bounded membership list.
func (s *Service) PageLoudness(ctx context.Context, refs []frontend.LoudnessRef) map[core.RatingKey]core.Loudness {
	out := map[core.RatingKey]core.Loudness{}
	if s == nil || s.o.DB == nil || len(refs) == 0 {
		return out
	}
	keys := make([]core.RatingKey, 0, len(refs))
	for _, r := range refs {
		if r.Key.IsPluginKey() {
			keys = append(keys, r.Key)
		}
	}
	active, err := s.activeMeasurements(ctx, keys)
	if err != nil {
		return out
	}
	type albumGain struct {
		tracks     map[core.RatingKey]measurement
		gain, peak float64
	}
	albums := map[core.RatingKey]albumGain{}
	for _, r := range refs {
		m, ok := active[r.Key]
		if !ok {
			continue
		}
		l := toLoudness(m.Result)
		if r.Parent != 0 {
			a, checked := albums[r.Parent]
			if !checked {
				current, err := s.albumMeasurements(ctx, r.Key)
				if err == nil && current.parent == r.Parent && current.set != "" {
					var lufs, dbfs float64
					if err := s.o.DB.QueryRowContext(ctx, `SELECT lufs, peak_dbfs FROM loudness_albums
						WHERE parent_key = ? AND measurement_set = ?`, int64(r.Parent), current.set).Scan(&lufs, &dbfs); err == nil {
						a = albumGain{current.tracks, round1(ReferenceLUFS - lufs), Result{PeakDBFS: dbfs}.PeakLinear()}
					}
				}
				albums[r.Parent] = a
			}
			if track, ok := a.tracks[r.Key]; ok && track.source == m.source {
				l.AlbumGainDB, l.AlbumPeak = &a.gain, &a.peak
			}
		}
		out[r.Key] = l
	}
	return out
}

// ForSource answers the measurement of the exact source playback opened.
func (s *Service) ForSource(ctx context.Context, key core.RatingKey, source string) (core.Loudness, bool) {
	if s == nil || s.o.DB == nil || source == "" {
		return core.Loudness{}, false
	}
	m, err := s.forSource(ctx, key, source)
	if err != nil {
		return core.Loudness{}, false
	}
	return toLoudness(m.Result), true
}

func toLoudness(r Result) core.Loudness {
	return core.Loudness{
		TrackGainDB: r.GainDB(),
		TrackPeak:   r.PeakLinear(),
		LUFS:        r.LUFS,
		Source:      core.LoudnessMeasured,
		Trim: &core.LoudnessTrim{
			StartMs: r.StartMs, EndMs: r.EndMs,
			FadeInEndMs: r.FadeInEndMs, FadeOutStartMs: r.FadeOutStartMs,
		},
	}
}
