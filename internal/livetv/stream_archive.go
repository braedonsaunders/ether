package livetv

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

// streamArchive retains the original channel's sealing context when its input
// is attached to another channel. Only the window is serialized for clients.
type streamArchive struct {
	ChannelArchive
	ChannelID string `json:"channelId"`
	SourceID  string `json:"sourceId,omitempty"`
	Timezone  string `json:"timezone,omitempty"`
}

func (a *streamArchive) days() int {
	if a == nil {
		return 0
	}
	return a.Days
}

func (src *StreamSource) setArchive(archive *streamArchive) {
	src.archive, src.ArchiveDays = archive, archive.days()
}

func (ch Channel) nativeArchive(timezone string) *streamArchive {
	if ch.Archive == nil {
		return nil
	}
	return &streamArchive{ChannelArchive: *ch.Archive, ChannelID: ch.ID, SourceID: ch.SourceID, Timezone: timezone}
}

func (ch Channel) archiveForInput(src StreamSource) *streamArchive {
	if src.archive != nil {
		return src.archive
	}
	if ch.Archive == nil || src.MergedFrom != "" || src.AutoFrom != "" {
		return nil
	}
	if src.ID == stableID(ch.ID, "playlist") || src.ID == stableID(ch.ID, "primary") {
		return ch.nativeArchive("")
	}
	return nil
}

type storedStreamSource struct {
	StreamSource
	Archive *streamArchive `json:"archive,omitempty"`
}

func (src *StreamSource) UnmarshalJSON(data []byte) error {
	type fields StreamSource
	var stored struct {
		fields
		Archive *streamArchive `json:"archive,omitempty"`
	}
	if err := json.Unmarshal(data, &stored); err != nil {
		return err
	}
	*src = StreamSource(stored.fields)
	src.archive = stored.Archive
	return nil
}

func marshalStoredChannel(ch Channel) ([]byte, error) {
	type fields Channel
	var inputs []storedStreamSource
	if len(ch.StreamSources) > 0 {
		inputs = make([]storedStreamSource, len(ch.StreamSources))
		for i, src := range ch.StreamSources {
			inputs[i] = storedStreamSource{StreamSource: src, Archive: src.archive}
		}
	}
	return json.Marshal(struct {
		fields
		StreamSources []storedStreamSource `json:"streamSources,omitempty"`
		ArchiveDays   *int                 `json:"archiveWindowDays,omitempty"`
	}{fields: fields(ch), StreamSources: inputs, ArchiveDays: archiveWindowForStorage(ch)})
}

func archiveWindowForStorage(ch Channel) *int {
	days := ch.ArchiveDays()
	if days == 0 && ch.Archive == nil {
		return nil
	}
	return &days
}

func (s *Service) streamArchiveURL(ctx context.Context, src StreamSource, archive streamArchive, start time.Time, duration time.Duration) (string, error) {
	if archive.Source != "" {
		origin := Channel{ID: archive.ChannelID, SourceID: archive.SourceID}
		plain, _, err := config.OpenWith(s.o.Sealer, archive.Source, archiveSourceContext(origin)...)
		if err != nil {
			return "", errArchiveURL
		}
		archive.Source = plain
	}
	// Old records didn't carry the timezone. The source lookup shares the
	// same cache as headers and provider admission.
	if archive.Timezone == "" && archive.Mode == "xtream" && archive.SourceID != "" {
		entry, err := s.sourceEntry(ctx, archive.SourceID)
		if err != nil {
			return "", errArchiveURL
		}
		archive.Timezone = entry.archiveTimezone
	}
	return archive.urlForStream(src.URL, archive.Timezone, start, duration, s.o.Now())
}

const (
	sqliteStreamArchive   = `json_extract(data,'$.kind')='iptv' AND COALESCE(json_extract(data,'$.archiveWindowDays'),json_extract(data,'$.archive.days'))>0`
	postgresStreamArchive = `data::jsonb->>'kind'='iptv' AND COALESCE((data::jsonb->>'archiveWindowDays')::integer,(data::jsonb->'archive'->>'days')::integer)>0`
)

func init() {
	const index = `CREATE INDEX IF NOT EXISTS livetv_stream_archive_channels ON livetv_channels(id) WHERE `
	store.Register("livetv", 43, index+sqliteStreamArchive)
	store.RegisterDialect("livetv", 43, store.Postgres, index+postgresStreamArchive)
	store.RegisterSQLiteApply("livetv", 43, migrateStreamArchives(store.SQLite, index+sqliteStreamArchive))
	store.RegisterPostgresApply("livetv", 43, migrateStreamArchives(store.Postgres, index+postgresStreamArchive))
}

func migrateStreamArchives(dialect store.Dialect, ddl string) func(context.Context, *sql.Tx) error {
	return func(ctx context.Context, tx *sql.Tx) error {
		if err := store.LockKey(ctx, dialect, tx, channelWriterLockKey); err != nil {
			return err
		}
		if err := backfillStreamArchives(ctx, tx); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, ddl)
		return err
	}
}

// Backfill existing local and attached inputs once, with no provider requests.
func backfillStreamArchives(ctx context.Context, tx *sql.Tx) error {
	lineup, err := channels(ctx, tx)
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT data FROM livetv_sources`)
	if err != nil {
		return err
	}
	zones := make(map[string]string)
	for rows.Next() {
		var raw []byte
		var src Source
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return err
		}
		if err := json.Unmarshal(raw, &src); err != nil {
			rows.Close()
			return err
		}
		zones[src.ID] = src.ArchiveTimezone
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	byID := make(map[string]Channel, len(lineup))
	for _, ch := range lineup {
		byID[ch.ID] = ch
	}
	for _, ch := range lineup {
		if ch.Kind != "iptv" {
			continue
		}
		ch.StreamSources = slices.Clone(ch.StreamSources)
		if len(ch.StreamSources) == 0 && ch.Archive != nil {
			ch.StreamSources = channelOwnBaseStreams(ch)
			if len(ch.StreamSources) != 0 {
				ch.StreamSources[0].setArchive(ch.nativeArchive(zones[ch.SourceID]))
			}
		}
		changed := ch.Archive != nil && len(ch.StreamSources) != 0
		for i := range ch.StreamSources {
			input := &ch.StreamSources[i]
			if input.archive != nil {
				continue
			}
			origin := ch
			donorID := input.MergedFrom
			if donorID == "" {
				donorID = input.AutoFrom
			}
			if donorID != "" {
				origin = byID[donorID]
			}
			for _, native := range channelOwnBaseStreams(origin) {
				if native.URL != input.URL {
					continue
				}
				archive := origin.archiveForInput(native)
				if archive != nil {
					stored := *archive
					if stored.Timezone == "" {
						stored.Timezone = zones[origin.SourceID]
					}
					input.setArchive(&stored)
					changed = true
				}
				break
			}
		}
		if !changed {
			continue
		}
		if err := writeMergeChannel(ctx, tx, ch); err != nil {
			return fmt.Errorf("backfill stream archives: %w", err)
		}
	}
	return nil
}
