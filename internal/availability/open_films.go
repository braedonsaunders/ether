package availability

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A new rule for what shows a title has to reach what an earlier version showed.
// The number of the rule stands in catalog_meta, not in a migration: a server from
// any version makes the pass once, behind its first pages, and an older version
// ignores the row.
const (
	// filmRulePass names the pass over the open films, filmRule its number. Raise
	// the number when open films have to be judged again.
	filmRulePass = "availability_rule:films"
	filmRule     = 1

	openFilmsBatch = 500
	// openFilmsAge is how old a film can be that its copies still speak for or against.
	openFilmsAge = 200 * 24 * time.Hour
)

// rulePass is the state of a pass as it is stored.
type rulePass struct {
	Rule   int    `json:"rule"`
	Cursor string `json:"cursor,omitempty"`
	Done   bool   `json:"done,omitempty"`
}

// rulePassStep is what one step of a pass has found.
type rulePassStep struct {
	cursor string
	last   bool
	keys   []core.RatingKey // the titles to judge again
}

// stepRulePass makes the next step of a pass that every server makes once for each
// number of a rule. find gets the cursor it returned last, "" at the start. It reads for
// as long as it takes and holds nobody up. Its marks and its place are stored together
// afterwards, so a stop goes on where it was.
func (s *Service) stepRulePass(ctx context.Context, name string, rule int, find func(ctx context.Context, cursor string) (rulePassStep, error)) (done bool, err error) {
	from, err := readRulePass(ctx, s.db, name, rule)
	if err != nil || from.Done {
		return from.Done, err
	}
	step, err := find(ctx, from.Cursor)
	if err != nil {
		return false, err
	}
	next, err := json.Marshal(rulePass{Rule: rule, Cursor: step.cursor, Done: step.last})
	if err != nil {
		return false, err
	}
	tx, finish, err := store.BeginJoinedTx(ctx, s.db)
	if err != nil {
		return false, err
	}
	defer finish()
	if pass, err := readRulePass(ctx, tx, name, rule); err != nil || pass != from {
		return pass.Done, err // another server has made this step meanwhile
	}
	if len(step.keys) > 0 {
		source, encoded := s.discoveryKeys(step.keys)
		if _, err := tx.ExecContext(ctx, judgeAgainSQL+"rating_key IN ("+source+")", encoded); err != nil {
			return false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_meta(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, name, string(next)); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	if len(step.keys) > 0 {
		s.carryReview = gateCarryReview{} // the review begins again with them
	}
	return step.last, nil
}

// rulePassDone reports that this server has made a pass for this number already.
func (s *Service) rulePassDone(ctx context.Context, name string, rule int) (bool, error) {
	pass, err := readRulePass(ctx, s.db, name, rule)
	return pass.Done, err
}

func readRulePass(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, name string, rule int) (rulePass, error) {
	var raw string
	if err := db.QueryRowContext(ctx, `SELECT v FROM catalog_meta WHERE k=?`, name).Scan(&raw); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return rulePass{}, err
	}
	var pass rulePass
	if raw != "" && json.Unmarshal([]byte(raw), &pass) != nil || pass.Rule != rule {
		pass = rulePass{Rule: rule}
	}
	return pass, nil
}

// beganKey is where the first start with these rules on this database is noted.
const beganKey = "availability_rule:began"

// beganWait is how long a start waits for the note. Without it nobody knows.
const beganWait = 3 * time.Second

// noteBeginning stores, before anybody can search, when a version with these rules first
// ran on this database. No later start moves it. What was found since can't be why an
// earlier version showed a film. Zero means that nobody knows.
func (s *Service) noteBeginning(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, beganWait)
	defer cancel()
	read := func() error {
		var raw string
		err := s.db.QueryRowContext(ctx, `SELECT v FROM catalog_meta WHERE k=?`, beganKey).Scan(&raw)
		if err == nil {
			s.began, _ = strconv.ParseInt(raw, 10, 64)
		}
		return err
	}
	if err := read(); !errors.Is(err, sql.ErrNoRows) {
		return // noted already, or a database without a catalogue
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO catalog_meta(k,v) VALUES(?,?) ON CONFLICT(k) DO NOTHING`, beganKey, strconv.FormatInt(s.now().Unix(), 10)); err == nil {
		_ = read() // another server can have been first
	}
}

// judgeOpenFilmsAgain marks the films that an earlier version opened, a part per
// cycle. Each stays visible until the review of carried openings has judged its saved
// copies.
func (s *Service) judgeOpenFilmsAgain(ctx context.Context) error {
	if s.filmsRejudged || !s.hasGateTable || !s.hasCatalogTitles {
		return nil
	}
	for _, step := range store.OnlineBackfills(ctx, s.db) {
		if !step.Finished && (strings.Contains(step.Migration, moviePublicationBackfill) || strings.Contains(step.Migration, torrentFileEvidenceBackfill)) {
			return nil // the update marks some of them itself
		}
	}
	done, err := s.stepRulePass(ctx, filmRulePass, filmRule, func(ctx context.Context, cursor string) (rulePassStep, error) {
		last := int64(core.MovieKey(0))
		if cursor != "" {
			if err := json.Unmarshal([]byte(cursor), &last); err != nil {
				return rulePassStep{}, err
			}
		}
		now := s.now()
		rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT g.rating_key FROM availability_gate g JOIN catalog_titles t ON t.key=g.rating_key
 JOIN catalog_home_release h ON h.key=t.key AND h.checked=1
 WHERE g.closed=0 AND g.policy NOT LIKE '`+reviewedAgain+`%' AND g.rating_key>? AND g.rating_key<? AND t.type='movie' AND t.manual_type='' AND t.released_ts>?
 AND NOT EXISTS (SELECT 1 FROM catalog_home_release_dates d WHERE d.key=t.key AND (d.kind=7 OR d.kind IN (4,5,6) AND d.released_ts<=?))
 ORDER BY g.rating_key LIMIT ?`, last, int64(core.ShowKey(0)), now.Add(-openFilmsAge).Unix(), now.AddDate(0, 0, 3).Unix(), openFilmsBatch)
		if err != nil {
			return rulePassStep{}, err
		}
		keys, err := scanKeys(rows)
		if err != nil || len(keys) == 0 {
			return rulePassStep{last: true}, err
		}
		next := strconv.FormatInt(int64(keys[len(keys)-1]), 10)
		return rulePassStep{cursor: next, last: len(keys) < openFilmsBatch, keys: keys}, nil
	})
	if err != nil {
		return err
	}
	s.filmsRejudged = done
	return nil
}

// judgedAgain finds the titles that are marked to be judged again.
func (s *Service) judgedAgain(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
	source, encoded := s.discoveryKeys(keys)
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT rating_key FROM availability_gate WHERE closed=0 AND policy LIKE '`+reviewedAgain+`%' AND rating_key IN (`+source+`)`, encoded)
	if err != nil {
		return nil, err
	}
	found, err := scanKeys(rows)
	return keySet(found), err
}

// settleDecidedMarks ends the second judgement of the titles that the present settings
// have decided meanwhile: a copy was proven while the title was marked, and the review
// passes over what has an answer.
func (s *Service) settleDecidedMarks(ctx context.Context, policy string) error {
	if s.marksSettled || !s.filmsRejudged || !s.episodesRejudged {
		return nil
	}
	const batch = 500
	for {
		rows, err := s.db.QueryContext(ctx, `SELECT marked.rating_key,MAX(decided.closed) FROM availability_gate marked
 JOIN availability_gate decided ON decided.policy=? AND decided.rating_key=marked.rating_key
 WHERE marked.closed=0 AND marked.policy LIKE '`+reviewedAgain+`%' GROUP BY marked.rating_key ORDER BY marked.rating_key LIMIT ?`, policy, batch)
		if err != nil {
			return err
		}
		closed := map[core.RatingKey]bool{}
		for rows.Next() {
			var key core.RatingKey
			var n int
			if err := rows.Scan(&key, &n); err != nil {
				rows.Close()
				return err
			}
			closed[key] = n != 0
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if len(closed) > 0 {
			if err := store.RunBackgroundTx(ctx, s.db, func(tx *sql.Tx) error {
				for key, closed := range closed {
					if err := settleJudgedAgain(ctx, tx, key, closed); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				return err
			}
		}
		if len(closed) < batch {
			break
		}
	}
	// A film that waits for its dates keeps its mark, and can be decided until then.
	return s.db.QueryRowContext(ctx, `SELECT NOT EXISTS (SELECT 1 FROM availability_gate WHERE policy LIKE '`+reviewedAgain+`%')`).Scan(&s.marksSettled)
}

// settleJudgedAgain ends a title's second judgement: a kept opening gets its own
// policy back, so that later changes of the settings are judged as always.
func settleJudgedAgain(ctx context.Context, tx *sql.Tx, key core.RatingKey, closed bool) error {
	const marked = `policy LIKE '` + reviewedAgain + `%' AND rating_key=?`
	own := `SUBSTR(availability_gate.policy,` + strconv.Itoa(len(reviewedAgain)+1) + `)`
	drop := `DELETE FROM availability_gate WHERE ` + marked
	if !closed {
		drop += ` AND EXISTS (SELECT 1 FROM availability_gate own WHERE own.policy=` + own + ` AND own.rating_key=availability_gate.rating_key)`
	}
	if _, err := tx.ExecContext(ctx, drop, int64(key)); err != nil || closed {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE availability_gate SET policy=`+own+` WHERE `+marked, int64(key))
	return err
}

func keySet(keys []core.RatingKey) map[core.RatingKey]bool {
	set := make(map[core.RatingKey]bool, len(keys))
	for _, key := range keys {
		set[key] = true
	}
	return set
}

func scanKeys(rows *sql.Rows) ([]core.RatingKey, error) {
	defer rows.Close()
	var keys []core.RatingKey
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

// playedFilms finds the films among keys that somebody has played: by what a viewer's
// watch state says, or because a real play was the proof of a saved copy.
func (s *Service) playedFilms(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
	source, encoded := s.discoveryKeys(keys)
	query, args := `SELECT DISTINCT rating_key FROM availability_releases WHERE reason=? AND rating_key IN (`+source+`)`, []any{playbackEvidenceReason, encoded}
	if rows, err := s.db.QueryContext(ctx, `SELECT 1 FROM state_watch LIMIT 0`); err == nil {
		rows.Close()
		query += ` UNION SELECT rating_key FROM state_watch WHERE (view_count>0 OR view_offset_ns>0) AND rating_key IN (` + source + `)`
		args = append(args, encoded)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	played, err := scanKeys(rows)
	if err != nil {
		return nil, err
	}
	return keySet(played), nil
}
