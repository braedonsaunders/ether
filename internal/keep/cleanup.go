package keep

import (
	"context"
	"database/sql"
	"regexp"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

// An account clean-up removes what nothing uses. ItemsProtected answers for the items
// Keep holds or adds, and for every automatic removal too. This file has the rest, for a
// clean-up alone: the torrents that Keep names without an item, by their hash. A new
// record that names a torrent some title is to have, or may go back to, belongs in one
// of the two; TestTorrentsOfEveryRecord lists them.

// cleanupStep has the indexes that let a clean-up ask about one torrent.
const cleanupStep = 62

// CleanupStep is the version of Keep's schema a clean-up needs. Its indexes are built
// after readiness, and a clean-up is refused until then.
const CleanupStep = cleanupStep

func init() {
	store.Register("keep", cleanupStep, `CREATE INDEX keep_jobs_failed_pick ON keep_jobs(keep_id,title_key,id) WHERE status='failed' AND reason='picked';
CREATE INDEX keep_replaced_content ON keep_replaced(content_key) WHERE protocol='torrent';`)
}

// reTorrent finds the torrents a record names, whatever shape it has: a release picked or
// put back (Pick), one a search found (withAnswer), what the feeds brought and the record
// beside it (fedOffer.Was), the release an automatic job goes on with (match.Resume), and
// the copies of a title that is imported (ImportTitle). A shape nobody knows here is read
// as well.
var reTorrent = regexp.MustCompile(`(?i)\b[0-9a-f]{40}\b`)

// wantedSQL are the records that name a torrent some title is to have: those of the open
// jobs, a pick that failed, which stays the title's until a person clears it, and those of
// the titles that an import keeps once there is room (ImportMissing).
const wantedSQL = `SELECT record FROM (
 SELECT resume_release AS record FROM keep_jobs WHERE status IN ('queued','running','waiting') AND resume_release<>''
 UNION ALL SELECT resume_release FROM keep_jobs j WHERE status='failed' AND reason='picked' AND id=(SELECT MAX(id) FROM keep_jobs WHERE keep_id=j.keep_id AND title_key=j.title_key)
 UNION ALL SELECT detail FROM keep_imports WHERE step=4) r`

// WantedTorrents are those of hashes that wantedSQL names. Nothing finds a record by its
// torrent, so the database looks through them for one, and only for many are they read.
func (s *Store) WantedTorrents(ctx context.Context, hashes []string) (map[string]bool, error) {
	asked := make(map[string]bool, len(hashes))
	for _, hash := range hashes {
		asked[hash] = true
	}
	query, args := wantedSQL, []any(nil)
	if len(hashes) == 1 {
		// Only a Sonarr or Radarr writes one in capitals.
		query, args = query+` WHERE record LIKE ? OR record LIKE ?`, []any{"%" + hashes[0] + "%", "%" + strings.ToUpper(hashes[0]) + "%"}
	}
	out := map[string]bool{}
	return out, s.each(ctx, query, func(rows *sql.Rows) error {
		var record string
		err := rows.Scan(&record)
		for _, hash := range reTorrent.FindAllString(record, -1) {
			if hash = strings.ToLower(hash); asked[hash] {
				out[hash] = true
			}
		}
		return err
	}, args...)
}

// LeftTorrents are those of hashes that a title held once and none holds now: a hold that
// is left with its routes, and a copy that was replaced by a better one, which a person or
// a repair may go back to.
func (s *Store) LeftTorrents(ctx context.Context, hashes []string) (map[string]bool, error) {
	out := map[string]bool{}
	for part := range slices.Chunk(hashes, 200) {
		in := `content_key IN (` + store.Placeholders(len(part)) + `)`
		if err := s.each(ctx, `SELECT content_key FROM keep_holds h WHERE protocol='torrent' AND `+in+` AND NOT EXISTS(SELECT 1 FROM keep_bindings b WHERE b.hold_id=h.id)
 UNION SELECT content_key FROM keep_replaced WHERE protocol='torrent' AND `+in, func(rows *sql.Rows) error {
			var hash string
			err := rows.Scan(&hash)
			out[hash] = true
			return err
		}, slices.Concat(anys(part), anys(part))...); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ImportState is how far an import is that is not done.
type ImportState string

const (
	ImportIsRead  ImportState = "reading" // a person can stop it, as the next two
	ImportIsReady ImportState = "ready"   // it waits for the confirmation, and is forgotten after a week
	ImportRuns    ImportState = "running" // it looks for the copies
	ImportEnds    ImportState = "ending"  // it was stopped, and binds what it kept by then once Keep is on
)

// ImportUnderWay is an import and the connection it is from.
type ImportUnderWay struct {
	Source string
	State  ImportState
}

// Importing are the imports that may still find a title's copy on an account. One knows
// many by a name or a link alone, and those it has not read yet not at all, so until it is
// done any item can be one of them. A title nothing of which was there (ImportMissing)
// waits for room and is searched for: it names nothing on an account but its torrents
// (wantedSQL). One whose copies could not be bound (importTurns) waits there too, and may
// have some. An import that nobody confirmed is over after a week, also while Keep is off
// and nobody forgets it (forgetImports).
func (s *Store) Importing(ctx context.Context) ([]ImportUnderWay, error) {
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return nil, err
	}
	var out []ImportUnderWay
	err = s.each(ctx, `SELECT source,MIN(step),MIN(CASE WHEN step=? AND detail LIKE '%"stopped":true%' THEN 1 ELSE 0 END) FROM keep_imports
 WHERE step IN (?,?,?) AND created_at>=? OR step IN (?,?) OR step=? AND tries>=? GROUP BY source ORDER BY source`, func(rows *sql.Rows) error {
		var i ImportUnderWay
		var step, stopped int
		err := rows.Scan(&i.Source, &step, &stopped)
		switch {
		case stopped == 1:
			i.State = ImportEnds
		case step < ImportReady:
			i.State = ImportIsRead
		case step == ImportReady:
			i.State = ImportIsReady
		default:
			i.State = ImportRuns
		}
		out = append(out, i)
		return err
	}, ImportKept, ImportRead, ImportHistory, ImportReady, ms(now.Add(-importForget)), ImportConfirmed, ImportKept, ImportMissing, importTurns)
	return out, err
}
