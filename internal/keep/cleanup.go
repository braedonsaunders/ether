package keep

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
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
// the titles of an import, however far it is: one goes on between two questions.
//
// A pass of a job writes down which torrents on an account it may still bind ("waits",
// match.Resume), as far as it saw them. What the job noted of its releases counts beside
// that (mayWait).
const wantedSQL = `SELECT resume_release,attempts FROM keep_jobs WHERE status IN ('queued','running','waiting')
 UNION ALL SELECT resume_release,'' FROM keep_jobs j WHERE status='failed' AND reason='picked' AND id=(SELECT MAX(id) FROM keep_jobs WHERE keep_id=j.keep_id AND title_key=j.title_key)
 UNION ALL SELECT detail,'' FROM keep_imports`

// mayWait are the torrents that a job could wait for by what it noted of its releases
// (Job.Attempts): those it last saw as unfinished, or could not read. The record cannot
// name one of an account that did not answer. A record that names none may be from before
// it named any, and then one noted as not held may be there, its files unknown at the time.
// So a title's releases that are not its own stay too, as long as it looks for one.
func mayWait(record, notes []byte) (out []string) {
	if len(notes) == 0 {
		return nil
	}
	var attempts []Attempt
	if json.Unmarshal(notes, &attempts) != nil {
		return reTorrent.FindAllString(string(notes), -1)
	}
	last := map[string]string{}
	for _, a := range attempts {
		last[a.Content] = a.Outcome
	}
	for hash, outcome := range last {
		switch outcome {
		case "pending", "missing", "unreadable":
			out = append(out, hash)
		case "not-held":
			if !bytes.Contains(record, []byte(`"waits"`)) {
				out = append(out, hash)
			}
		}
	}
	return out
}

// WantedTorrents are those of hashes that wantedSQL names. Nothing finds a record by its
// torrent: all are gone through, and for one torrent only those that name it are read. The
// database would take longer to look through them.
func (s *Store) WantedTorrents(ctx context.Context, hashes []string) (map[string]bool, error) {
	asked := make(map[string]bool, len(hashes))
	one := ""
	for _, hash := range hashes {
		if one = strings.ToLower(hash); one != "" {
			asked[one] = true
		}
	}
	out := map[string]bool{}
	if len(asked) == 0 {
		return out, nil
	}
	var lower []byte
	names := func(text []byte) bool {
		if len(hashes) != 1 {
			return true
		}
		lower = lower[:0]
		for _, c := range text { // a Sonarr or Radarr writes one in capitals
			if 'A' <= c && c <= 'Z' {
				c += 'a' - 'A'
			}
			lower = append(lower, c)
		}
		return bytes.Contains(lower, []byte(one))
	}
	return out, s.each(ctx, wantedSQL, func(rows *sql.Rows) error {
		var record, notes sql.RawBytes
		if err := rows.Scan(&record, &notes); err != nil {
			return err
		}
		var found []string
		if names(record) {
			found = reTorrent.FindAllString(string(record), -1)
		}
		if names(notes) {
			found = append(found, mayWait(record, notes)...)
		}
		for _, hash := range found {
			if hash = strings.ToLower(hash); asked[hash] {
				out[hash] = true
			}
		}
		return nil
	})
}

func leftSQL(n int) string {
	in := `content_key IN (` + store.Placeholders(n) + `)`
	return `SELECT content_key FROM keep_holds h WHERE protocol='torrent' AND ` + in + ` AND NOT EXISTS(SELECT 1 FROM keep_bindings b WHERE b.hold_id=h.id)
 UNION SELECT content_key FROM keep_replaced WHERE protocol='torrent' AND ` + in
}

// LeftTorrents are those of hashes that a title held once and none holds now: a hold that
// is left with its routes, and a copy that was replaced by a better one, which a person or
// a repair may go back to.
func (s *Store) LeftTorrents(ctx context.Context, hashes []string) (map[string]bool, error) {
	out := map[string]bool{}
	for part := range slices.Chunk(hashes, 200) {
		if err := s.each(ctx, leftSQL(len(part)), func(rows *sql.Rows) error {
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
// waits for room and is looked for once more then. Its torrents are known (wantedSQL), but
// a copy without one is found by a name, so such a title counts too, as does one whose
// copies could not be bound (importTurns) and may be there. An import that nobody confirmed is over after a week, also while Keep is off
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
	if err != nil {
		return nil, err
	}
	err = s.each(ctx, `SELECT source,detail FROM keep_imports WHERE step=? AND tries<? ORDER BY source`, func(rows *sql.Rows) error {
		i := ImportUnderWay{State: ImportRuns}
		var detail sql.RawBytes
		if err := rows.Scan(&i.Source, &detail); err != nil || slices.ContainsFunc(out, func(o ImportUnderWay) bool { return o.Source == i.Source }) {
			return err
		}
		var t ImportTitle
		if err := json.Unmarshal(detail, &t); err != nil || slices.ContainsFunc(t.Copies, ImportCopy.named) {
			out = append(out, i) // one that cannot be read may name any
		}
		return nil
	}, ImportMissing, importTurns)
	return out, err
}

// named reports whether the copy is looked for by a name alone (match.Finder).
func (c ImportCopy) named() bool {
	return !reTorrent.MatchString(c.Hash) && c.Size > 0 && (c.Name != "" || len(c.From) > 0)
}
