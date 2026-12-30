package newznab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("newznab_refused_accounts", 1, `
CREATE TABLE newznab_refused_accounts (
  indexer_id TEXT NOT NULL,
  function TEXT NOT NULL,
  refused TEXT NOT NULL,
  endpoint TEXT NOT NULL,
  since_ns BIGINT NOT NULL,
  retry_at_ns BIGINT NOT NULL,
  times INTEGER NOT NULL,
  code INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (indexer_id, function)
);`)
}

const (
	// An indexer that turns the account away is asked again after a growing
	// pause. The first is short: some answer "wrong key" while their own
	// database is down.
	refusedPauseMin = 5 * time.Minute
	refusedPauseMax = 6 * time.Hour
	// refusedProbeTime is how long the one request sent after a pause holds
	// back the others. Its answer ends that earlier.
	refusedProbeTime = 2 * time.Minute
	// refusedReread is how often a node that rests looks whether another
	// node's request, or the owner's Test there, was accepted.
	refusedReread   = time.Minute
	maxRefusalWords = 200
)

func refusedPause(times int) time.Duration {
	return min(refusedPauseMax, refusedPauseMin<<min(max(times, 1)-1, 10))
}

// refusedAccount is the rest an indexer gets after it turned Ether's account
// away: a wrong key, a suspended or an unverified account. It belongs to the
// address and key that were refused, so a change of either ends it.
//
// Some accounts may search but not download, or lack one kind of search. So a
// refusal rests one API function while the same key is accepted for others,
// and the whole account when it isn't.
type refusedAccount struct {
	mu       sync.Mutex
	account  cooldownAccount
	loadedAt time.Time // the latest look at the stored rests
	unread   bool      // which failed
	rests    map[string]*refusedState
	accepted map[string]time.Time // when each function last was
}

// wholeAccount is the rest of every function. The others are the t= of a request.
const (
	wholeAccount     = "*"
	functionSearch   = "search"
	functionDownload = "get"
)

type refusedState struct {
	refused string // the function whose refusal began it
	code    int    // what turned the account away; 403 alone is never a wrong key
	times   int    // refusals in a row
	since   time.Time
	at      time.Time // the latest refusal
	until   time.Time
	stored  int64 // retry_at_ns this node last read or wrote
	saved   bool  // the latest refusal has reached the database
	probe   bool  // until belongs to a request under way, not to a refusal
}

func (r *refusedAccount) clear() { r.rests, r.accepted = nil, nil }

// restLocked is the rest that holds for a function, and its name.
func (r *refusedAccount) restLocked(function string) (*refusedState, string) {
	if s := r.rests[wholeAccount]; s != nil {
		return s, wholeAccount
	}
	return r.rests[function], function
}

// putLocked keeps a rest and drops those it takes the place of.
func (r *refusedAccount) putLocked(function string, s *refusedState) {
	if r.rests == nil {
		r.rests = map[string]*refusedState{}
	}
	if function == wholeAccount {
		clear(r.rests)
	}
	r.rests[function] = s
}

// tellLocked reports a rest the owner has to know of. Without one kind of
// search the others still find what there is.
func (r *refusedAccount) tellLocked() bool {
	return r.rests[wholeAccount] != nil || r.rests[functionSearch] != nil || r.rests[functionDownload] != nil
}

type apiFunctionKey struct{}

func withAPIFunction(ctx context.Context, function string) context.Context {
	return context.WithValue(ctx, apiFunctionKey{}, function)
}

func apiFunction(ctx context.Context) string {
	function, _ := ctx.Value(apiFunctionKey{}).(string)
	return function
}

// accountRestError is Ether's own refusal to ask such an indexer.
type accountRestError struct {
	name  string
	until time.Time
	code  int // what began the rest; a 403 is never reported as a wrong key
}

func (e *accountRestError) Error() string {
	return fmt.Sprintf("indexer %q refused Ether's account and is asked again later", e.name)
}
func (e *accountRestError) Unwrap() error { return core.ErrSourceAuth }

// accountRefused reports that ae turns the account away, not one request.
// A 403 from the indexer's own address rests too: it can be an IP ban or a
// challenge rather than a wrong key, and no owner text calls it one (B3).
func (c *Client) accountRefused(ae *APIError, resp *http.Response) bool {
	// A saved download link can still carry an earlier key. A redirect
	// to a sign-in page can drop it, so check the entire request chain.
	key := c.Config().APIKey
	for res := resp; res != nil && res.Request != nil; res = res.Request.Response {
		for name, values := range res.Request.URL.Query() {
			if strings.EqualFold(name, "apikey") {
				for _, value := range values {
					if value != key {
						return false
					}
				}
			}
		}
	}
	switch ae.DocumentCode {
	case 100, 101, 102:
		return true
	case 0:
		return (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) && resp.Request != nil && c.ownAddress(resp.Request.URL.String())
	}
	return false
}

// Snapshot both identities from the same configuration. A backend's
// password is part of its search identity, but not its rate limit key.
type requestAccounts struct {
	cooldown, refused cooldownAccount
}

func (c *Client) requestAccounts() requestAccounts {
	cfg := c.Config()
	account := cooldownAccountFor(cfg)
	keys := requestAccounts{cooldown: account, refused: account}
	if cfg.UsesBackend() {
		keys.refused.endpoint = searchIdentity(cfg)
	}
	return keys
}

// noteBackendRefused rests the account for a backend's refusal, in the
// function's name the request carries (searches are tagged in
// backendSearch, downloads in their fetch paths).
func (c *Client) noteBackendRefused(ctx context.Context, err error) {
	var refused *AccountRefusedError
	if !errors.As(err, &refused) {
		return
	}
	code := refused.Code
	if code == 0 {
		code = http.StatusUnauthorized
	}
	c.noteAccountRefused(ctx, &APIError{Code: code, HTTPStatus: code, Description: "sign-in refused"})
}

func (c *Client) ownAddress(rawURL string) bool {
	own := hostKey(c.Config().URL)
	return own != "" && hostKey(rawURL) == own
}

// loadRefusedAccount reads the rest a run before this one left, so that no
// Play has to.
func (c *Client) loadRefusedAccount() {
	if c.db == nil {
		return
	}
	c.refused.mu.Lock()
	defer c.refused.mu.Unlock()
	c.loadRefusedLocked(context.Background())
}

// loadRefusedLocked reads the stored rests once, and then now and again while
// one lasts. A database that doesn't answer is asked again as seldom.
func (c *Client) loadRefusedLocked(ctx context.Context) {
	r, account, now := &c.refused, c.requestAccounts().refused, c.now()
	if r.account != account {
		if r.account.id != "" {
			r.loadedAt, r.unread = now, false // the change dropped what was stored
		}
		r.account = account
		r.clear()
	}
	if c.db == nil || !r.loadedAt.IsZero() && (len(r.rests) == 0 && !r.unread || now.Sub(r.loadedAt) < refusedReread) {
		return
	}
	r.loadedAt, r.unread = now, true
	stored, err := c.readRefused(ctx, account)
	if err != nil {
		return // what this node knows still holds
	}
	r.unread = false
	limit := now.Add(refusedPauseMax)
	for function, s := range stored {
		if own := r.rests[function]; own != nil && own.stored == s.stored {
			stored[function] = own
		} else if s.until.After(limit) {
			s.until = limit // the clock was set back
		}
	}
	for function, own := range r.rests {
		if !own.saved && stored[function] == nil {
			stored[function] = own // its write is still on the way
		}
	}
	r.rests = stored
}

func (c *Client) readRefused(ctx context.Context, account cooldownAccount) (map[string]*refusedState, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	rows, err := c.db.QueryContext(ctx, `SELECT function, refused, since_ns, retry_at_ns, times, code FROM newznab_refused_accounts WHERE indexer_id=? AND endpoint=?`, account.id, account.endpoint)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]*refusedState{}
	for rows.Next() {
		var function string
		var since int64
		s := &refusedState{saved: true}
		if err := rows.Scan(&function, &s.refused, &since, &s.stored, &s.times, &s.code); err != nil {
			return nil, err
		}
		s.since, s.until = time.Unix(0, since), time.Unix(0, s.stored)
		out[function] = s
	}
	return out, rows.Err()
}

// accountRest refuses a request to an indexer that turned Ether's account
// away. After the pause the first request with send set goes out as the one
// probe, and all others wait for its answer. Keep work never is that probe,
// nor a request for capabilities, which many indexers answer without a key.
func (c *Client) accountRest(ctx context.Context, send bool) error {
	if core.IndexerPurpose(ctx) == core.IndexerPurposeTest {
		return nil
	}
	if c.Config().UsesBackend() {
		// A backend search is several lookups under one reservation
		// apiece; claiming the single probe here would refuse the
		// probe's own later lookups. The first whole search after the
		// pause is the try instead (gated in backendSearch).
		send = false
	}
	function := apiFunction(ctx)
	r := &c.refused
	r.mu.Lock()
	defer r.mu.Unlock()
	c.loadRefusedLocked(ctx)
	rest, name := r.restLocked(function)
	if rest == nil {
		return nil
	}
	now := c.now()
	_, _, caps := capsRequest(ctx)
	if now.Before(rest.until) || caps || keepFlight(ctx) {
		return &searchGapError{until: later(rest.until, now), err: &accountRestError{name: c.Name(), until: rest.until, code: rest.code}}
	}
	if !send {
		return nil
	}
	until := now.Add(refusedProbeTime)
	if c.db != nil {
		claimCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		res, err := c.db.ExecContext(store.WithoutSQLiteWriterWait(claimCtx), `UPDATE newznab_refused_accounts SET retry_at_ns=?
WHERE indexer_id=? AND function=? AND endpoint=? AND (retry_at_ns<=? OR retry_at_ns=?)`, until.UnixNano(), r.account.id, name, r.account.endpoint, now.UnixNano(), rest.stored)
		if err == nil {
			if n, rowErr := res.RowsAffected(); rowErr == nil && n == 0 {
				// Another node's request is under way, or was answered.
				r.loadedAt = time.Time{}
				c.loadRefusedLocked(ctx)
				if rest, _ = r.restLocked(function); rest == nil {
					return nil
				} else if now.Before(rest.until) {
					return &searchGapError{until: rest.until, err: &accountRestError{name: c.Name(), until: rest.until, code: rest.code}}
				}
			} else {
				rest.stored = until.UnixNano()
			}
		}
	}
	rest.until, rest.probe = until, true
	return nil
}

// refusedForLocked is what a refusal of function rests: that function, or the
// whole account. A code 102 may speak of one kind of search, so there it needs
// the plain one, or a download, to be refused as well.
func (r *refusedAccount) refusedForLocked(function string, code int) string {
	if function == "" || r.rests[wholeAccount] != nil {
		return wholeAccount
	}
	var since time.Time // of the first refusal of another function
	for other, s := range r.rests {
		if other != function && (since.IsZero() || s.since.Before(since)) {
			since = s.since
		}
	}
	for other, at := range r.accepted {
		if other != function && !at.Before(since) {
			return function
		}
	}
	if since.IsZero() && (code == 102 || r.rests[function] != nil) || code == 102 && function != functionSearch && function != functionDownload {
		return function
	}
	return wholeAccount
}

// noteAccountRefused starts or lengthens the rest.
func (c *Client) noteAccountRefused(ctx context.Context, ae *APIError) {
	_, _, caps := capsRequest(ctx)
	if caps || core.IndexerPurpose(ctx) == core.IndexerPurposeTest {
		return
	}
	function := apiFunction(ctx)
	r := &c.refused
	r.mu.Lock()
	if rest, _ := r.restLocked(function); rest == nil && !r.unread {
		r.loadedAt = time.Time{} // another node may have been refused already
	}
	c.loadRefusedLocked(context.WithoutCancel(ctx))
	if sent, ok := ctx.Value(cooldownAccountKey{}).(requestAccounts); ok && sent.refused != r.account {
		r.mu.Unlock()
		return // the refusal belongs to a configuration since replaced
	}
	now := c.now()
	rest, _ := r.restLocked(function)
	if rest != nil && !rest.probe && now.Before(rest.until) {
		r.mu.Unlock()
		return // sent before the rest began
	}
	name := r.refusedForLocked(function, ae.Code)
	delete(r.accepted, function)
	if rest == nil {
		rest = &refusedState{refused: function, since: now}
	}
	if name == wholeAccount {
		for _, s := range r.rests {
			rest.times = max(rest.times, s.times-1)
			if s.since.Before(rest.since) {
				rest.since = s.since
			}
		}
	}
	rest.times++
	if rest.code == 0 || rest.code == http.StatusForbidden {
		rest.code = ae.Code // a clear key answer outranks an earlier 403
	}
	rest.at, rest.probe, rest.saved = now, false, false
	rest.until = now.Add(refusedPause(rest.times))
	rest.stored, r.loadedAt = rest.until.UnixNano(), now
	r.putLocked(name, rest)
	saved, account, tell := *rest, r.account, r.tellLocked()
	r.mu.Unlock()
	c.saveRefused(account, name, saved)
	c.log.Warn("indexer refused Ether's account", "indexer", logredact.IndexerRef(c.indexerID()), "function", name, "code", ae.Code, "times", saved.times, "retry_at", saved.until)
	if tell {
		c.publishDomainEvent(events.EventIndexerAccountRefused, events.IndexerAccountRefusedPayload{
			IndexerID: c.indexerID(), IndexerName: c.Name(), Code: ae.Code, Message: c.refusalWords(ae.Description), Since: saved.since.UTC(), RetryAt: saved.until.UTC(),
		})
	}
}

// saveRefused stores a rest in the place of the account's, or of all others
// when it is that one.
func (c *Client) saveRefused(account cooldownAccount, name string, s refusedState) {
	if c.db == nil {
		return
	}
	c.queueUsageJob(func(ctx context.Context) error {
		tx, err := c.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, `DELETE FROM newznab_refused_accounts WHERE indexer_id=? AND (?=1 OR function IN (?,?))`, account.id, store.BoolInt(name == wholeAccount), name, wholeAccount); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO newznab_refused_accounts(indexer_id, function, refused, endpoint, since_ns, retry_at_ns, times, code) VALUES (?,?,?,?,?,?,?,?)
ON CONFLICT(indexer_id, function) DO UPDATE SET refused=excluded.refused, endpoint=excluded.endpoint, since_ns=excluded.since_ns, retry_at_ns=excluded.retry_at_ns, times=excluded.times, code=excluded.code`,
			account.id, name, s.refused, account.endpoint, s.since.UnixNano(), s.stored, s.times, s.code); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		c.refused.mu.Lock()
		defer c.refused.mu.Unlock()
		if own := c.refused.rests[name]; own != nil && own.at.Equal(s.at) {
			own.saved = true
		}
		return nil
	})
}

// noteAccountUndecided ends the turn of a probe whose answer said nothing of
// the account, so that the next request may ask.
func (c *Client) noteAccountUndecided(ctx context.Context) {
	r := &c.refused
	r.mu.Lock()
	defer r.mu.Unlock()
	if rest, _ := r.restLocked(apiFunction(ctx)); rest != nil && rest.probe {
		rest.until, rest.probe = c.now(), false
	}
}

// noteAccountAccepted ends the rest of a function: an answer that needs the
// key arrived to a request sent at began. The rest that began with another
// function goes on for that one alone.
func (c *Client) noteAccountAccepted(function string, began time.Time) {
	r := &c.refused
	r.mu.Lock()
	if r.account != c.requestAccounts().refused {
		r.mu.Unlock()
		return
	}
	if r.accepted == nil {
		r.accepted = map[string]time.Time{}
	}
	r.accepted[function] = c.now()
	rest, name := r.restLocked(function)
	if rest == nil || began.Before(rest.at) {
		r.mu.Unlock()
		return
	}
	if len(r.rests) == 1 && (name == function || rest.refused == function || rest.refused == "") {
		r.mu.Unlock()
		c.endRefused(false)
		return
	}
	told, account := r.tellLocked(), r.account
	delete(r.rests, name)
	if name == wholeAccount {
		if rest.probe {
			rest.until, rest.probe = c.now(), false
		}
		rest.stored, rest.saved = rest.until.UnixNano(), false
		r.putLocked(rest.refused, rest)
		saved := *rest
		told = told && !r.tellLocked()
		r.mu.Unlock()
		c.saveRefused(account, saved.refused, saved)
	} else {
		told = told && !r.tellLocked()
		r.mu.Unlock()
		if c.db != nil {
			c.queueUsageJob(func(ctx context.Context) error {
				_, err := c.db.ExecContext(ctx, `DELETE FROM newznab_refused_accounts WHERE indexer_id=? AND function=?`, account.id, name)
				return err
			})
		}
	}
	if told {
		c.publishAccountAccepted()
	}
}

func (c *Client) publishAccountAccepted() {
	c.publishDomainEvent(events.EventIndexerAccountAccepted, events.IndexerAccountAcceptedPayload{IndexerID: c.indexerID(), IndexerName: c.Name()})
}

// forgetRefusedAccount drops every rest and closes the owner's problem.
func (c *Client) forgetRefusedAccount() { c.endRefused(true) }

// endRefused does that. all forgets also which functions the account may use.
func (c *Client) endRefused(all bool) {
	r := &c.refused
	r.mu.Lock()
	known, told, id := len(r.rests) > 0, r.tellLocked(), r.account.id
	r.rests = nil
	if all {
		r.accepted = nil
	}
	r.loadedAt, r.unread = c.now(), false // the rows go with the queued write
	r.mu.Unlock()
	if id == "" {
		id = c.cooldownAccount().id
	}
	if told {
		c.publishAccountAccepted()
	}
	if c.db == nil {
		return
	}
	c.queueUsageJob(func(ctx context.Context) error {
		res, err := c.db.ExecContext(ctx, `DELETE FROM newznab_refused_accounts WHERE indexer_id=?`, id)
		if err != nil || known {
			return err
		}
		if n, rowErr := res.RowsAffected(); rowErr == nil && n > 0 {
			c.publishAccountAccepted()
		}
		return nil
	})
}

// refusedHealth reports a known rest for the status pages: "auth_failed"
// when the indexer turned the key away, "refused" when only a 403 did
// (which can be a ban or a challenge, never called a wrong key), and ""
// when no rest worth telling of holds.
func (c *Client) refusedHealth(ctx context.Context) string {
	c.refused.mu.Lock()
	defer c.refused.mu.Unlock()
	c.loadRefusedLocked(ctx)
	if !c.refused.tellLocked() {
		return ""
	}
	for _, s := range c.refused.rests {
		if s.code != http.StatusForbidden {
			return "auth_failed"
		}
	}
	return "refused"
}

var (
	wordsLink  = regexp.MustCompile(`(?i)\b(?:https?://|www\.)\S+`)
	wordsEmail = regexp.MustCompile(`\S+@\S+\.\S+`)
)

// refusalWords is what the indexer said, without its address, the key or an
// e-mail address.
func (c *Client) refusalWords(s string) string {
	cfg := c.Config()
	s = strings.Join(strings.Fields(strings.ToValidUTF8(s, "")), " ")
	hide := func(secret, with string) {
		if len(secret) >= 4 {
			s = regexp.MustCompile("(?i)"+regexp.QuoteMeta(secret)).ReplaceAllLiteralString(s, with)
		}
	}
	hide(cfg.APIKey, "[key]")
	hide(url.QueryEscape(cfg.APIKey), "[key]")
	s = wordsLink.ReplaceAllLiteralString(s, "[link]")
	s = wordsEmail.ReplaceAllLiteralString(s, "[e-mail]")
	if u, err := url.Parse(cfg.URL); err == nil {
		hide(u.Host, "[address]")
		hide(u.Hostname(), "[address]")
		// The site's own name without "api.": some answer from there.
		if parts := strings.Split(u.Hostname(), "."); len(parts) > 2 {
			hide(strings.Join(parts[len(parts)-2:], "."), "[address]")
		}
	}
	s = logredact.String(s)
	if utf8.RuneCountInString(s) > maxRefusalWords {
		s = string([]rune(s)[:maxRefusalWords]) + "…"
	}
	return s
}
