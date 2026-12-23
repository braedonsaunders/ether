package keep

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A kept show gets the episodes it misses by itself, a season at a time. Each
// look at a season reads what there is anew (seasonFacts), one function says
// what comes next (nextStep), and that is done and written down. So a look that
// was cut off anywhere is simply made again.
//
// A season's row has what nothing else says: when it is looked at next and what
// it waits for, the leads at work, and what became of the releases before them.
// It is the show's by key, not its keep's, and stays for seasonAfter once nobody
// keeps the show, so that one that is stopped and kept again neither gets the
// same release twice nor is searched at once again.
//
// The leader alone writes it (changeSeason), but for the request to look at a
// season (askSeason, askMissing), which counts marks, so that one made during a
// look is not lost.
const seasonTurnStep = 41

func init() {
	// look_at is when to look, NULL while the season rests until something
	// changes; waits is what it waits for (SeasonWaits*). leads and tried are
	// seasonLead and seasonTried, '' for none. edited_at is when a person last
	// changed what the show wants, searched_at when a search of the season that a source answered
	// last ended, seen_at when a pass last found the show kept.
	store.Register("keep", seasonTurnStep, `
CREATE TABLE keep_seasons(
 show_key INTEGER NOT NULL,
 season INTEGER NOT NULL,
 look_at BIGINT,
 marks INTEGER NOT NULL DEFAULT 0,
 waits TEXT NOT NULL DEFAULT '',
 leads TEXT NOT NULL DEFAULT '',
 tried TEXT NOT NULL DEFAULT '',
 edited_at BIGINT NOT NULL DEFAULT 0,
 searched_at BIGINT NOT NULL DEFAULT 0,
 seen_at BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY(show_key,season)
);
CREATE INDEX keep_seasons_look ON keep_seasons(look_at,show_key,season) WHERE look_at IS NOT NULL;
CREATE INDEX keep_seasons_leads ON keep_seasons(show_key,season) WHERE leads<>'';
`)
}

// seasonAfter is how long a season's row stays once nobody keeps the show.
const seasonAfter = 30 * 24 * time.Hour

// seasonLead is a season's job at work, or one whose end no look has seen to.
type seasonLead struct {
	Job     int64   `json:"job"`
	Content string  `json:"content"`
	Keeps   []int64 `json:"keeps"` // it was chosen for, its own among them
	Made    int64   `json:"made"`
}

// seasonTried is what is known of a release for the season. With an empty
// Content it is of no release: Keeps are put off until Until.
type seasonTried struct {
	Content string    `json:"content,omitempty"`
	End     SeasonEnd `json:"end,omitempty"` // of its last lead; EndRelease: not again for the season
	Until   int64     `json:"until,omitempty"`
	// At is when this was last written. An edit of the show and time end what
	// Keeps, Ends, Unclear and Again say (seasonFacts.counts).
	At int64 `json:"at"`
	// Accounts: until then no account takes any release, so no other lead is
	// made for the season either.
	Accounts bool    `json:"accounts,omitempty"`
	Sent     []int64 `json:"sent,omitempty"`  // when its leads that sent it were made
	Ends     int     `json:"ends,omitempty"`  // of leads that found it nothing for their episode
	Keeps    []int64 `json:"keeps,omitempty"` // it is nothing for these
	// Of a torrent that is held: how many readings in a row could not tell what
	// is in it, and until when it is not read again.
	Unclear int   `json:"unclear,omitempty"`
	Again   int64 `json:"again,omitempty"`
}

// maxTried bounds what is remembered of a season's releases.
const maxTried = 30

// seasonState is a season's row.
type seasonState struct {
	seasonKey
	lookAt   time.Time // zero while it rests
	marks    int64
	waits    string
	leads    []seasonLead
	tried    []seasonTried
	edited   time.Time
	searched time.Time
}

const seasonColumns = `show_key,season,COALESCE(look_at,0),marks,waits,leads,tried,edited_at,searched_at`

func scanSeason(row interface{ Scan(...any) error }) (seasonState, error) {
	var st seasonState
	var look, edited, searched int64
	var leads, tried string
	err := row.Scan(&st.show, &st.season, &look, &st.marks, &st.waits, &leads, &tried, &edited, &searched)
	if errors.Is(err, sql.ErrNoRows) {
		return st, ErrNotFound
	}
	st.lookAt, st.edited, st.searched = fromMS(look), fromMS(edited), fromMS(searched)
	for raw, into := range map[string]any{leads: &st.leads, tried: &st.tried} {
		if err == nil && raw != "" {
			if err = json.Unmarshal([]byte(raw), into); err != nil {
				err = fmt.Errorf("keep: season %d of show %d: %w", st.season, st.show, err)
			}
		}
	}
	return st, err
}

// readSeason reads a season's row; ErrNotFound without one.
func (s *Store) readSeason(ctx context.Context, season seasonKey) (seasonState, error) {
	return scanSeason(s.db.QueryRowContext(ctx, `SELECT `+seasonColumns+` FROM keep_seasons WHERE show_key=? AND season=?`, season.show, season.season))
}

// changeSeason has change work on the season's row, locked and as it is now, in
// a transaction of the leader, and writes it. st is the row a look went by: if
// somebody asked for another look since, its time stays, whatever change says.
func (s *Store) changeSeason(ctx context.Context, st seasonState, change func(*Store, *seasonState) error) error {
	return s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		in := s.WithTx(tx)
		row, err := scanSeason(tx.QueryRowContext(ctx, `SELECT `+seasonColumns+` FROM keep_seasons WHERE show_key=? AND season=?`+store.ForUpdate(store.DialectOf(s.pool)), st.show, st.season))
		if err != nil {
			return err
		}
		look, marks := row.lookAt, row.marks
		if err := change(in, &row); err != nil {
			return err
		}
		if marks != st.marks {
			row.lookAt, row.waits = look, ""
		}
		var leads, tried []byte
		if len(row.leads) > 0 {
			if leads, err = json.Marshal(row.leads); err != nil {
				return err
			}
		}
		if row.tried = fewTried(row.tried); len(row.tried) > 0 {
			if tried, err = json.Marshal(row.tried); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE keep_seasons SET look_at=NULLIF(CAST(? AS BIGINT),0),waits=?,leads=?,tried=?,searched_at=? WHERE show_key=? AND season=?`,
			ms(row.lookAt), row.waits, string(leads), string(tried), ms(row.searched), row.show, row.season)
		return err
	})
}

// fewTried drops what goes over maxTried: first what was never sent and does not
// rule the release out, then the longest ago.
func fewTried(tried []seasonTried) []seasonTried {
	last := func(t seasonTried) int64 {
		if len(t.Sent) == 0 {
			return 0
		}
		return slices.Max(t.Sent)
	}
	for len(tried) > maxTried {
		least := 0
		for i, t := range tried {
			if cmp.Or(cmp.Compare(store.BoolInt(t.End == EndRelease), store.BoolInt(tried[least].End == EndRelease)), cmp.Compare(last(t), last(tried[least]))) < 0 {
				least = i
			}
		}
		tried = slices.Delete(tried, least, least+1)
	}
	return tried
}

// askSeason has a season looked at now and reports whether it has a row.
func (s *Store) askSeason(ctx context.Context, season seasonKey, at time.Time) (bool, error) {
	if ok, err := s.applied(ctx, "keep", seasonTurnStep); err != nil || !ok {
		return false, err
	}
	n, err := changedRows(s.db.ExecContext(ctx, `UPDATE keep_seasons SET look_at=?,marks=marks+1,waits='' WHERE show_key=? AND season=?`, ms(at), season.show, season.season))
	return n > 0, err
}

// startOver forgets how many sends the seasons of a show have spent, and with
// counts what was searched for its episodes: a person asked for something else.
// The pass that follows has them looked at. The show is locked.
func (s *Store) startOver(ctx context.Context, show core.RatingKey, at time.Time, counts bool) error {
	if ok, err := s.applied(ctx, "keep", seasonStep, seasonAutoStep, seasonTurnStep); err != nil || !ok {
		return err
	}
	lock := func(table string) error {
		if store.DialectOf(s.pool) != store.Postgres {
			return nil
		}
		_, err := s.db.ExecContext(ctx, `SELECT 1 FROM `+table+` WHERE show_key=? ORDER BY season FOR UPDATE`, show)
		return err
	}
	if counts {
		if err := lock(`keep_season_searches`); err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE keep_season_candidates SET searches=0,searched_at=0,tries=0,tried_at=0 WHERE show_key=?`, show); err != nil {
			return err
		}
	}
	if err := lock(`keep_seasons`); err != nil {
		return err
	}
	set := `edited_at=?`
	if counts {
		set += `,searched_at=0`
	}
	_, err := s.db.ExecContext(ctx, `UPDATE keep_seasons SET `+set+` WHERE show_key=?`, ms(at), show)
	return err
}

// askMissing has every season looked at of which the show keeps an episode that
// never had a copy, at the end of its pass with the show locked. Specials have
// no season's job.
func (s *Store) askMissing(ctx context.Context, sh showRow, at time.Time) error {
	if ok, err := s.applied(ctx, "keep", seasonTurnStep); err != nil || !ok {
		return err
	}
	by := showReason(sh.id)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO keep_seasons(show_key,season,look_at,marks)
SELECT CAST(? AS BIGINT),m.season,CAST(? AS BIGINT),1 FROM keep_members m JOIN keep_titles k ON k.title_key=m.title_key AND k.scope='title' AND k.slot=?
 JOIN keep_reasons r ON r.keep_id=k.id AND r.reason=? AND r.source=? JOIN keep_bindings b ON b.keep_id=k.id AND b.title_key=k.title_key
 WHERE m.show_id=? AND m.season>0 AND NOT `+everHeldSQL+` GROUP BY m.season ORDER BY m.season
 ON CONFLICT(show_key,season) DO UPDATE SET look_at=excluded.look_at,marks=keep_seasons.marks+1,waits=''`, sh.key, ms(at), sh.slot, by.Reason, by.Source, sh.id); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE keep_seasons SET seen_at=? WHERE show_key=?`, ms(at), sh.key)
	return err
}

// pruneSeasonTurns deletes the rows of shows that nobody has kept for
// seasonAfter.
func (s *Store) pruneSeasonTurns(ctx context.Context, now time.Time) error {
	if ok, err := s.applied(ctx, "keep", seasonTurnStep); err != nil || !ok {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM keep_seasons WHERE seen_at<? AND NOT EXISTS(SELECT 1 FROM keep_titles k WHERE k.scope='show' AND k.title_key=keep_seasons.show_key)`, ms(now.Add(-seasonAfter)))
	return err
}
