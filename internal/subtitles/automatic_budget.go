package subtitles

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/langtag"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("subtitles_auto", 1, `
 CREATE TABLE subtitles_auto_attempts (
 viewer_id INTEGER NOT NULL, rating_key INTEGER NOT NULL,
 token TEXT NOT NULL, retry_at INTEGER NOT NULL, spent INTEGER NOT NULL DEFAULT 0,
 status TEXT NOT NULL, PRIMARY KEY(viewer_id, rating_key));
 CREATE TABLE subtitles_auto_provider_pause (
 provider TEXT PRIMARY KEY, until_at INTEGER NOT NULL);
 `)
	// Legacy attempts did not record a language. Until their rest is over they
	// hold back every language of the title (automaticRelease.oldRows).
	store.Register("subtitles_auto", 2, `
 CREATE TABLE subtitles_auto_attempts_by_language (
 viewer_id INTEGER NOT NULL, rating_key INTEGER NOT NULL, language TEXT NOT NULL,
 token TEXT NOT NULL, retry_at INTEGER NOT NULL, spent INTEGER NOT NULL DEFAULT 0,
 status TEXT NOT NULL, PRIMARY KEY(viewer_id, rating_key, language));
 INSERT INTO subtitles_auto_attempts_by_language (viewer_id,rating_key,language,token,retry_at,spent,status)
 SELECT viewer_id,rating_key,'','',retry_at,spent,'cancelled' FROM subtitles_auto_attempts;
 DROP TABLE subtitles_auto_attempts;
 ALTER TABLE subtitles_auto_attempts_by_language RENAME TO subtitles_auto_attempts;
 `)
	store.Register("subtitles_auto", 3, `ALTER TABLE subtitles_auto_attempts ADD COLUMN lookup_key TEXT NOT NULL DEFAULT '';`)
	store.Register("subtitles_auto", 4, `ALTER TABLE subtitles_auto_attempts ADD COLUMN failures INTEGER NOT NULL DEFAULT 0;`)
	// Attempts count per release. The old table stays for older nodes of a cluster,
	// and its rows go on counting as far as automaticRelease.oldRows says.
	store.Register("subtitles_auto", 5, `
 CREATE TABLE subtitles_auto_releases (
 viewer_id INTEGER NOT NULL, rating_key INTEGER NOT NULL, language TEXT NOT NULL, release_sig TEXT NOT NULL,
 token TEXT NOT NULL, retry_at INTEGER NOT NULL, spent INTEGER NOT NULL DEFAULT 0,
 status TEXT NOT NULL, lookup_key TEXT NOT NULL DEFAULT '', failures INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(viewer_id, rating_key, language, release_sig));
 `)
	tables := []string{"subtitles_auto_attempts", "subtitles_auto_releases"}
	store.RegisterViewerPurge("subtitles_auto", tables, func(ctx context.Context, tx *sql.Tx, id int64) error {
		for _, table := range tables {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE viewer_id=?`, id); err != nil {
				return err
			}
		}
		return nil
	})
	store.RegisterViewerMerge("subtitles_auto", tables, mergeAutomaticBudget)
}

// AutomaticBudget is the shared-database arbitration boundary for automatic
// subtitle work. It does not schedule playback work or authorize a viewer.
// Callers must establish actual playing, effective preferences and current
// manual/source revisions before using it. Cache reads need no reservation.
//
// The spent bit MUST be committed before any quota-consuming provider request.
// Only a clear refusal takes it back. After a crash, a timeout or an ambiguous
// HTTP outcome the file may have been counted: that permits one more request a
// day later, and then none. Attempts are scoped to a viewer, playable title,
// normalized language and release. Use the playable episode rating key, never its
// show/season key.
type AutomaticBudget struct{ db *sql.DB }

// automaticRelease is a release as the budget counts it: by its name, like the index
// of the stored files. The hash that index adds once it is known is left out. It can
// become known between two plays, and the second must not start the count again.
type automaticRelease struct {
	sig string
	old []any // the lookup keys that a row from before can have for this release
}

func automaticReleaseOf(name, hash string) automaticRelease {
	r := automaticRelease{sig: releaseSig(name)}
	names := []string{name}
	if hash != "" {
		names = append(names, subtitleCacheRelease(name, hash))
	}
	for _, name := range names {
		for _, mode := range []string{"always", "foreign-only"} {
			for _, style := range []string{"", "normal", "sdh"} {
				r.old = append(r.old, automaticLookupKey(name, Preferences{Mode: mode, Style: style}))
			}
		}
	}
	return r
}

// automaticLookupKey identifies the lookup that ended an attempt.
func automaticLookupKey(cacheRelease string, prefs Preferences) string {
	sum := sha256.Sum256([]byte(cacheRelease + "\x00" + prefSig(prefs)))
	return hex.EncodeToString(sum[:16])
}

// oldRows selects the rows that versions before counted per title, as far as they hold
// for the release at the time given. A row whose lookup key names the release goes on
// counting for it, and for no other. One without a key, or without a token because two
// viewers were joined, doesn't show its release: it holds back every release of the
// title until its retry_at, and from then on it counts for none.
func (r automaticRelease) oldRows(viewer int64, key core.RatingKey, language string, now time.Time) (string, []any) {
	return ` FROM subtitles_auto_attempts WHERE viewer_id=? AND rating_key=? AND (language='' OR language=?)
 AND ((token='' OR lookup_key='') AND retry_at>? OR token<>'' AND lookup_key IN (?` + strings.Repeat(",?", len(r.old)-1) + `))`,
		append([]any{viewer, int64(key), language, now.UnixMilli()}, r.old...)
}

const (
	automaticSearchRest    = 6 * time.Hour  // also the least after a refusal
	automaticUncertainRest = 24 * time.Hour // from the request
	automaticLongestRest   = 7 * 24 * time.Hour

	// The column failures counts refusals in its units and requests with an
	// unknown outcome in its tens; its hundreds are the time of the first refusal
	// in Unix seconds. Spend counts the request as unknown until its outcome is
	// known. Two unknown outcomes end the attempts. So does the third refusal, but
	// not on the day of the first: that is a daily limit.
	automaticUnknownOutcome = 10
	automaticFirstRefusal   = 100
	automaticRefusals       = 3
)

// automaticBlocked is the condition under which row t holds back a new attempt at
// the time given twice. A row spent by a version without the column has no
// failures; its retry_at is six hours after its start, and then it gets its one more
// request: most of them were refused, and the row doesn't say which.
//
// So does a row that 0.4.2 or 0.4.3-beta.1 left cancelled and spent when a play ended
// after a failed file: it has its worker's token and a counted request, and no player
// got a file. If one was stored all the same, the release finds it before it asks here.
// Joining two viewers empties the token, and one of them may have got a file: such a
// row stays closed.
func automaticBlocked(t string) string {
	return strings.ReplaceAll(`(t.spent=0 AND t.retry_at>? OR t.spent=1 AND NOT ((t.status IN ('error','quota','reserved')
 OR t.status='cancelled' AND t.token<>'' AND t.failures<>0)
 AND t.failures%100<20 AND t.failures%10<3 AND t.retry_at<=?))`, "t.", t+".")
}

func NewAutomaticBudget(db *sql.DB) *AutomaticBudget { return &AutomaticBudget{db: db} }

// canStartPreparedDownload is a read-only eligibility check for displaying a
// default. Begin and Spend remain the authority when a fetch actually starts.
func (b *AutomaticBudget) canStartPreparedDownload(ctx context.Context, viewer int64, key core.RatingKey, lang string, release automaticRelease, now time.Time, openSubtitles bool) bool {
	if b == nil || b.db == nil {
		return false
	}
	checkPause := 0
	if openSubtitles {
		checkPause = 1
	}
	lang = langtag.Normalize(lang)
	old, args := release.oldRows(viewer, key, lang, now)
	args = append(args, now.UnixMilli(), now.UnixMilli(), viewer, int64(key), lang, release.sig, now.UnixMilli(), now.UnixMilli(), checkPause, now.UnixMilli())
	var allowed bool
	err := b.db.QueryRowContext(ctx, `SELECT NOT EXISTS (SELECT 1`+old+` AND `+automaticBlocked("subtitles_auto_attempts")+`
 ) AND NOT EXISTS (
 SELECT 1 FROM subtitles_auto_releases WHERE viewer_id=? AND rating_key=? AND language=? AND release_sig=? AND `+automaticBlocked("subtitles_auto_releases")+`
 ) AND (?=0 OR NOT EXISTS (
 SELECT 1 FROM subtitles_auto_provider_pause WHERE provider='opensubtitles' AND until_at>?
 ))`, args...).Scan(&allowed)
	return err == nil && allowed
}

// AutomaticAttempt is an opaque fencing token for one search attempt. It cannot
// be constructed outside this package. A replacement search invalidates it.
type AutomaticAttempt struct {
	viewer          int64
	key             core.RatingKey
	language, token string
	release         automaticRelease
}

var ErrAutomaticBudgetUnavailable = errors.New("automatic subtitle budget unavailable")

// Begin reserves search work, with a durable six-hour negative/retry boundary.
// Expiry allows another search, and another download as far as automaticBlocked does.
// A release's first attempt takes over the failures of the old rows that name it.
// SQL errors fail closed.
func (b *AutomaticBudget) Begin(ctx context.Context, viewer int64, key core.RatingKey, language string, release automaticRelease, now time.Time) (AutomaticAttempt, bool, error) {
	language = langtag.Normalize(language)
	if b == nil || b.db == nil || viewer <= 0 || language == "" || release.sig == "" || (key.Kind() != core.KindMovie && key.Kind() != core.KindEpisode) {
		return AutomaticAttempt{}, false, ErrAutomaticBudgetUnavailable
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return AutomaticAttempt{}, false, err
	}
	a := AutomaticAttempt{viewer: viewer, key: key, language: language, token: hex.EncodeToString(nonce[:]), release: release}
	old, oldArgs := release.oldRows(viewer, key, language, now)
	args := []any{viewer, int64(key), language, release.sig, a.token, now.Add(automaticSearchRest).UnixMilli()}
	args = append(append(args, oldArgs...), oldArgs...)
	args = append(args, now.UnixMilli(), now.UnixMilli(), now.UnixMilli(), now.UnixMilli())
	result, err := b.db.ExecContext(ctx, `INSERT INTO subtitles_auto_releases(viewer_id,rating_key,language,release_sig,token,retry_at,spent,status,failures)
 SELECT ?,?,?,?,?,?,0,'searching',COALESCE((SELECT MAX(CASE WHEN spent=1 AND failures=0 THEN 10 ELSE failures END)`+old+`),0)
 WHERE NOT EXISTS (SELECT 1`+old+` AND `+automaticBlocked("subtitles_auto_attempts")+`)
 ON CONFLICT(viewer_id,rating_key,language,release_sig) DO UPDATE SET token=excluded.token,retry_at=excluded.retry_at,status='searching',lookup_key='',spent=0
 WHERE NOT `+automaticBlocked("subtitles_auto_releases"), args...)
	if err != nil {
		return AutomaticAttempt{}, false, err
	}
	n, err := result.RowsAffected()
	return a, n == 1 && err == nil, err
}

// Spend commits the reservation of one request. A false result MUST prohibit the
// download. This conditional write also fences expired/replaced search workers.
// Repeated Spend calls with the same token are false (not idempotent permission).
func (b *AutomaticBudget) Spend(ctx context.Context, a AutomaticAttempt, now time.Time, openSubtitles bool) (bool, error) {
	if b == nil || b.db == nil || a.token == "" {
		return false, ErrAutomaticBudgetUnavailable
	}
	old, oldArgs := a.release.oldRows(a.viewer, a.key, a.language, now)
	args := []any{now.Add(automaticUncertainRest).UnixMilli(), automaticUnknownOutcome, a.viewer, int64(a.key), a.language, a.release.sig, a.token, now.UnixMilli()}
	args = append(append(args, oldArgs...), now.UnixMilli(), now.UnixMilli(), openSubtitles, now.UnixMilli())
	result, err := b.db.ExecContext(ctx, `UPDATE subtitles_auto_releases SET spent=1,status='reserved',retry_at=?,failures=failures+?
 WHERE viewer_id=? AND rating_key=? AND language=? AND release_sig=? AND token=? AND spent=0 AND status='searching' AND retry_at>?
 AND NOT EXISTS (SELECT 1`+old+` AND `+automaticBlocked("subtitles_auto_attempts")+`)
 AND (?=0 OR NOT EXISTS (SELECT 1 FROM subtitles_auto_provider_pause WHERE provider='opensubtitles' AND until_at>?))`, args...)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1 && err == nil, err
}

// refused takes a spent reservation back after a clear refusal, which counts no
// file. The attempts rest as long as the service says, at least six hours. The
// third refusal ends them, or if the first was less than a day ago, they rest
// until that day is over. A service that was still resting was not asked, which is
// no refusal.
func (b *AutomaticBudget) refused(ctx context.Context, a AutomaticAttempt, r *refusedError, now time.Time) error {
	if b == nil || b.db == nil || a.token == "" {
		return ErrAutomaticBudgetUnavailable
	}
	// Nobody else writes the row while it is reserved with this token.
	const mine = ` WHERE viewer_id=? AND rating_key=? AND language=? AND release_sig=? AND token=? AND spent=1 AND status='reserved'`
	key := []any{a.viewer, int64(a.key), a.language, a.release.sig, a.token}
	var failures int64
	if err := b.db.QueryRowContext(ctx, `SELECT failures FROM subtitles_auto_releases`+mine, key...).Scan(&failures); err != nil {
		return err
	}
	failures -= automaticUnknownOutcome
	until, ended := now.Add(automaticSearchRest), 0
	if r.until.After(until) {
		until = r.until
	}
	if !r.unasked {
		failures++
		if failures < automaticFirstRefusal {
			failures += now.Unix() * automaticFirstRefusal
		}
		if failures%10 >= automaticRefusals {
			if day := time.Unix(failures/automaticFirstRefusal, 0).Add(24 * time.Hour); !now.Before(day) {
				ended = 1
			} else if day.After(until) {
				until = day
			}
		}
	}
	if last := now.Add(automaticLongestRest); until.After(last) {
		until = last
	}
	_, err := b.db.ExecContext(ctx, `UPDATE subtitles_auto_releases SET status='quota',retry_at=?,failures=?,spent=?`+mine,
		append([]any{until.UnixMilli(), failures, ended}, key...)...)
	return err
}

// Finish stores bounded, secret-free machine status. It never refunds a spent
// reservation. Failure to persist a status cannot turn an uncertain request into
// a retry. A search finishing after replacement cannot change the new worker.
func (b *AutomaticBudget) Finish(ctx context.Context, a AutomaticAttempt, status string) error {
	return b.finish(ctx, a, status, "")
}

func (b *AutomaticBudget) finish(ctx context.Context, a AutomaticAttempt, status, lookupKey string) error {
	if b == nil || b.db == nil || a.token == "" {
		return ErrAutomaticBudgetUnavailable
	}
	switch status {
	case "no_match", "cancelled", "quota", "error", "cached", "attached", "paused":
	default:
		return errors.New("invalid automatic subtitle status")
	}
	_, err := b.db.ExecContext(ctx, `UPDATE subtitles_auto_releases SET status=?,lookup_key=?,
 retry_at=CASE WHEN ?='paused' THEN COALESCE((SELECT until_at FROM subtitles_auto_provider_pause WHERE provider='opensubtitles'),retry_at) ELSE retry_at END
 WHERE viewer_id=? AND rating_key=? AND language=? AND release_sig=? AND token=?`, status, lookupKey, status, a.viewer, int64(a.key), a.language, a.release.sig, a.token)
	return err
}

// Pause persists the provider's complete Retry-After/quota deadline, without
// shortening it to an HTTP worker's wait budget. A shorter concurrent pause never
// overrides a longer one. Call this before finishing a quota-limited attempt.
func (b *AutomaticBudget) Pause(ctx context.Context, until time.Time) error {
	if b == nil || b.db == nil {
		return ErrAutomaticBudgetUnavailable
	}
	_, err := b.db.ExecContext(ctx, `INSERT INTO subtitles_auto_provider_pause(provider,until_at) VALUES('opensubtitles',?)
 ON CONFLICT(provider) DO UPDATE SET until_at=excluded.until_at
 WHERE subtitles_auto_provider_pause.until_at<excluded.until_at`, until.UnixMilli())
	return err
}

func (b *AutomaticBudget) openSubtitlesPaused(ctx context.Context, now time.Time) (bool, error) {
	var paused bool
	err := b.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM subtitles_auto_provider_pause WHERE provider='opensubtitles' AND until_at>?)`, now.UnixMilli()).Scan(&paused)
	return paused, err
}

// fallbackPaused reports a pause that began after the attempt's reservation: it
// covers only the first match, and a later one may come from OpenSubtitles.
func (b *AutomaticBudget) fallbackPaused(ctx context.Context, c Candidate, now time.Time) bool {
	if c.ProviderID != "opensubtitles" {
		return false
	}
	paused, err := b.openSubtitlesPaused(ctx, now)
	return paused || err != nil
}

// AutomaticStatus is safe for structured logs and an owner status adapter. No
// credentials, release names, URLs or raw provider responses are stored here.
type AutomaticStatus struct {
	Status  string
	Spent   bool
	RetryAt time.Time
}

// recentLookupMiss knows the release by the lookup key, which old rows have too.
func (b *AutomaticBudget) recentLookupMiss(ctx context.Context, viewer int64, key core.RatingKey, lang, lookupKey string, now time.Time) bool {
	const miss = ` WHERE viewer_id=? AND rating_key=? AND language=? AND status='no_match' AND lookup_key=? AND retry_at>?`
	args := []any{viewer, int64(key), lang, lookupKey, now.UnixMilli()}
	var found bool
	err := b.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM subtitles_auto_releases`+miss+` UNION ALL SELECT 1 FROM subtitles_auto_attempts`+miss+`)`,
		append(args, args...)...).Scan(&found)
	return err == nil && found
}

func (b *AutomaticBudget) Status(ctx context.Context, viewer int64, key core.RatingKey, language, release string) (AutomaticStatus, error) {
	if b == nil || b.db == nil {
		return AutomaticStatus{}, ErrAutomaticBudgetUnavailable
	}
	var out AutomaticStatus
	var spent int
	var retry int64
	err := b.db.QueryRowContext(ctx, `SELECT status,spent,retry_at FROM subtitles_auto_releases WHERE viewer_id=? AND rating_key=? AND language=? AND release_sig=?`, viewer, int64(key), langtag.Normalize(language), releaseSig(release)).Scan(&out.Status, &spent, &retry)
	out.Spent = spent != 0
	out.RetryAt = time.UnixMilli(retry)
	return out, err
}

// Merge preserves either identity's spent bit and invalidates in-flight searches.
func mergeAutomaticBudget(ctx context.Context, tx *sql.Tx, from, into int64) error {
	for _, t := range []struct{ name, key string }{
		{"subtitles_auto_attempts", "rating_key,language"},
		{"subtitles_auto_releases", "rating_key,language,release_sig"},
	} {
		merge := strings.NewReplacer("$table", t.name, "$key", t.key).Replace(`INSERT INTO $table(viewer_id,$key,token,retry_at,spent,status,failures)
 SELECT ?,$key,'',retry_at,spent,'cancelled',failures FROM $table WHERE viewer_id=?
 ON CONFLICT(viewer_id,$key) DO UPDATE SET token='',status='cancelled',
 failures=CASE WHEN excluded.failures>$table.failures THEN excluded.failures ELSE $table.failures END,
 spent=CASE WHEN excluded.spent>$table.spent THEN excluded.spent ELSE $table.spent END,
 retry_at=CASE WHEN excluded.retry_at>$table.retry_at THEN excluded.retry_at ELSE $table.retry_at END`)
		if _, err := tx.ExecContext(ctx, merge, into, from); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+t.name+` WHERE viewer_id=?`, from); err != nil {
			return err
		}
	}
	return nil
}
