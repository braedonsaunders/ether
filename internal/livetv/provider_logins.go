package livetv

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("livetv", 19, `CREATE TABLE livetv_login_slots(source_id TEXT NOT NULL, login_id TEXT NOT NULL, slot INTEGER NOT NULL, holder TEXT NOT NULL, until_ms BIGINT NOT NULL, PRIMARY KEY(source_id,login_id,slot));
 CREATE TABLE livetv_login_streams(source_id TEXT NOT NULL, login_id TEXT NOT NULL, stream_key TEXT NOT NULL, url TEXT NOT NULL, PRIMARY KEY(source_id,login_id,stream_key));`)
	store.Register("livetv", 32, `ALTER TABLE livetv_login_slots ADD COLUMN claimed_ms BIGINT NOT NULL DEFAULT 0;`)
}

// Unknown panels and M3U accounts default to one connection, without asking
// the owner to discover or configure a provider's limits.
func loginLimit(a *ProviderAccount) int {
	if a != nil && a.MaxConnections > 0 {
		return min(a.MaxConnections, 100)
	}
	return 1
}

func (s *Service) prepareLogins(ctx context.Context, src *Source) error {
	if len(src.Logins) == 0 {
		if old, err := s.storedSourceByID(ctx, src.ID); err == nil {
			src.LoginPool = old.LoginPool || len(old.Logins) > 0
		}
		return nil
	}
	src.LoginPool = true
	if len(src.Logins) > 15 {
		return fmt.Errorf("a source supports at most 16 logins")
	}
	old, err := s.storedSourceByID(ctx, src.ID)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return err
	}
	seen := map[string]bool{}
	for i := range src.Logins {
		l := &src.Logins[i]
		if l.ID == "" {
			l.ID = randomID()
		}
		if len(l.ID) > 100 || seen[l.ID] || l.ID == "primary" {
			return fmt.Errorf("logins need unique IDs")
		}
		seen[l.ID] = true
		l.Account, l.Error = nil, ""
		for _, prev := range old.Logins {
			if prev.ID == l.ID {
				if l.Password == redactedSecret {
					if sourceMoved(src, old) {
						return errSourceSecretMoved
					}
					l.Password = prev.Password
				}
				if l.PlaylistURL == redactedSecret {
					l.PlaylistURL = prev.PlaylistURL
				}
				if l.Username == prev.Username && l.Password == prev.Password && l.PlaylistURL == prev.PlaylistURL && !sourceMoved(src, old) {
					l.Account = prev.Account
				}
			}
		}
		if src.Auth != nil && src.Auth.Type == "xtream" {
			l.Username = strings.TrimSpace(l.Username)
			if l.Username == "" || l.Password == "" || l.Password == redactedSecret {
				return fmt.Errorf("login %d needs a username and password", i+2)
			}
			l.PlaylistURL = ""
			if l.Username == src.Auth.Username {
				return fmt.Errorf("login %d repeats the primary username", i+2)
			}
			for j := 0; j < i; j++ {
				if src.Logins[j].Username == l.Username {
					return fmt.Errorf("login %d repeats another username", i+2)
				}
			}
		} else {
			if !validHTTP(l.PlaylistURL) {
				return fmt.Errorf("login %d needs an HTTP(S) playlist URL", i+2)
			}
			if l.PlaylistURL == src.PlaylistURL {
				return fmt.Errorf("login %d repeats the primary playlist", i+2)
			}
			for j := 0; j < i; j++ {
				if src.Logins[j].PlaylistURL == l.PlaylistURL {
					return fmt.Errorf("login %d repeats another playlist", i+2)
				}
			}
			l.Username, l.Password = "", ""
		}
		l.Label = providerNickname(*l)
	}
	return nil
}

func (s *Service) refreshLogins(ctx context.Context, src *Source, primary []Channel, refreshing bool) error {
	if !src.LoginPool && len(src.Logins) == 0 {
		return nil
	}
	src.loginStreams = map[string]map[string]string{}
	if (src.Auth == nil || src.Auth.Type != "xtream") && src.Account == nil {
		src.Account = &ProviderAccount{Status: "Active", MaxConnections: 1, CheckedAt: s.o.Now()}
	}
	for i := range src.Logins {
		l := &src.Logins[i]
		if src.Auth != nil && src.Auth.Type == "xtream" {
			a := *src.Auth
			a.Username = l.Username
			a.Password = l.Password
			acct, _, err := newXtreamAPI(s, &a).account(ctx, s.o.Now())
			switch {
			case acct != nil:
				l.Account = acct
			case errors.Is(err, errPanelRefused):
				l.Error = loginRefusedNote
				l.Account = &ProviderAccount{Status: "Disabled", CheckedAt: s.o.Now().UTC()}
			default:
				l.Error = "login unavailable" // what it said before still counts
			}
			continue
		}
		// M3U tokens belong to the URL; primary HTTP credentials are never sent
		// to the additional account's host.
		// prepareLogins carries the account over only for the same login.
		// Until its playlist is fully matched, keep its previous addresses.
		if l.Account != nil {
			src.loginStreams[l.ID] = nil
		}
		text, _, err := s.readURLWith(ctx, l.PlaylistURL, maxPlaylistBytes, nil, "playlist")
		if err != nil {
			l.Error = "could not fetch this login's playlist"
			continue
		}
		cs, err := ParseM3U(strings.NewReader(text), src.ID)
		if err != nil {
			l.Error = "could not read this login's playlist"
			continue
		}
		mapped, err := matchLoginLineup(primary, cs)
		if err != nil {
			// A login saved during an outage must match once before use.
			// Only an owner save rejects the whole source for that mismatch.
			if l.Account == nil && !refreshing {
				return fmt.Errorf("login %d: %w", i+2, err)
			}
			if l.Account == nil || len(mapped) == 0 {
				l.Error = "could not read this login's playlist"
				continue
			}
			s.logger().Warn("Live TV login playlist is incomplete", "source", src.ID, "login", i+2, "unmatched", len(primary)-len(mapped))
		}
		src.loginStreams[l.ID] = mapped
		l.Account = &ProviderAccount{Status: "Active", MaxConnections: 1, CheckedAt: s.o.Now().UTC()}
	}
	return nil
}

// Match on stable provider IDs first, then a credential-independent URL path.
// Return the unambiguous matches even on error so an existing login can
// still serve those channels. A new login must match the whole lineup.
func matchLoginLineup(primary, extra []Channel) (map[string]string, error) {
	indexes := []map[string][]Channel{{}, {}, {}}
	keys := func(c Channel) []string {
		u, _ := url.Parse(c.StreamURL)
		pattern := ""
		if u != nil {
			pattern = u.Host + u.Path
		}
		return []string{c.GuideID, streamIDOf(c.StreamURL), pattern}
	}
	for _, c := range extra {
		for i, k := range keys(c) {
			if k != "" {
				indexes[i][k] = append(indexes[i][k], c)
			}
		}
	}
	out := map[string]string{}
	used := map[string]string{}
	var mismatch error
	for _, c := range primary {
		var match *Channel
		for i, k := range keys(c) {
			if k != "" && len(indexes[i][k]) == 1 {
				v := indexes[i][k][0]
				match = &v
				break
			}
		}
		if match != nil {
			previous, taken := used[match.ID]
			if !taken {
				key := tapKey(c.StreamURL, nil)
				used[match.ID] = key
				out[key] = match.StreamURL
				continue
			}
			// Neither channel can safely claim the same alternate.
			delete(out, previous)
		}
		if mismatch == nil {
			mismatch = fmt.Errorf("playlist does not match channel %q", c.Name)
		}
	}
	return out, mismatch
}

// writeLoginStreams makes the stored stream addresses of a source's further
// logins equal the fetched ones. Only what changed is written, new addresses
// before old ones go. Sealing is randomised, so addresses are compared opened.
func (s *Service) writeLoginStreams(ctx context.Context, write guideImportWriter, size func() int, src Source, storage string) (changed bool, err error) {
	type row struct{ login, key, sealed string }
	rows, err := s.o.DB.QueryContext(ctx, `SELECT login_id,stream_key,url FROM livetv_login_streams WHERE source_id=?`, storage)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	same := map[[2]string]bool{}
	var gone, fresh []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.login, &r.key, &r.sealed); err != nil {
			return false, err
		}
		streams, present := src.loginStreams[r.login]
		if present && streams == nil {
			continue // unread, unlike a removed login or a complete empty list
		}
		raw, wanted := streams[r.key]
		if !wanted {
			gone = append(gone, r)
			continue
		}
		old, _, err := config.OpenWith(s.o.Sealer, r.sealed, "livetv_login_streams", src.ID, r.login, r.key)
		same[[2]string{r.login, r.key}] = err == nil && old == raw
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	rows.Close()
	for login, streams := range src.loginStreams {
		for key, raw := range streams {
			if same[[2]string{login, key}] {
				continue
			}
			sealed, err := config.SealWith(s.o.Sealer, raw, "livetv_login_streams", src.ID, login, key)
			if err != nil {
				return false, err
			}
			fresh = append(fresh, row{login, key, sealed})
		}
	}
	written := func(int) { changed = true }
	if err := writeGuideRows(write, size, fresh, func(tx *sql.Tx, rows []row) error {
		args := make([]any, 0, len(rows)*4)
		for _, r := range rows {
			args = append(args, storage, r.login, r.key, r.sealed)
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO livetv_login_streams(source_id,login_id,stream_key,url) VALUES `+batchValues("(?,?,?,?)", len(rows))+`
			ON CONFLICT(source_id,login_id,stream_key) DO UPDATE SET url=excluded.url`, args...)
		return err
	}, written); err != nil {
		return changed, err
	}
	err = writeGuideRows(write, size, gone, func(tx *sql.Tx, rows []row) error {
		args := []any{storage}
		for _, r := range rows {
			args = append(args, r.login, r.key)
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM livetv_login_streams WHERE source_id=? AND (login_id,stream_key) IN (`+batchValues("(?,?)", len(rows))+`)`, args...)
		return err
	}, written)
	return changed, err
}

type loginPool struct {
	running  bool // the loop that renews the places
	mu       sync.Mutex
	live     map[string]*loginLease
	failed   map[string]time.Time
	full     map[string]time.Duration // the rest of a full one, which ends with a stream on it
	claiming map[string]chan struct{}
	accounts map[string]*ProviderAccount // read since the last import (recheckLogin)
	silent   map[string]time.Time        // when a source's panel last didn't answer that
	refused  map[string]loginRefusal
	asked    map[string]*loginAnswer
	ended    map[string]time.Time   // when a stream last ended on a sign-in
	before   map[string][]time.Time // and the ends before that one, for a sign-in with more than one line
	who      map[string]string      // whose sign-in all this is about (know)
	promised map[string]time.Time   // places of other servers, until when
}

// initLocked makes the maps. Caller holds mu.
func (p *loginPool) initLocked() {
	if p.live == nil {
		p.live = map[string]*loginLease{}
		p.failed = map[string]time.Time{}
		p.full = map[string]time.Duration{}
		p.claiming = map[string]chan struct{}{}
	}
}

// newest is what the provider last said of a sign-in.
func (p *loginPool) newest(login string, imported *ProviderAccount) *ProviderAccount {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.newestLocked(login, imported)
}

func (p *loginPool) newestLocked(login string, imported *ProviderAccount) *ProviderAccount {
	if a := p.accounts[login]; a != nil && (imported == nil || a.CheckedAt.After(imported.CheckedAt)) {
		return a
	}
	return imported
}

// loginRecheckAfter is how old a provider's count of open connections may be before it
// refuses somebody, and loginRecheckWait how long they wait for a new one.
const (
	loginRecheckAfter = 10 * time.Second
	loginRecheckWait  = 4 * time.Second
	loginRecheckLeast = time.Second // less than this is no question
)

// recheckLogin asks an Xtream panel once more how many connections a sign-in has open,
// when its last count is all that keeps a stream from it. That count comes with an
// import, hours ago. A stream that ran then, one of Ether's own above all, stood in it
// until the next one, and a sign-in for one stream stayed full all that time. It is nil
// when there is nothing newer. A panel that doesn't answer keeps nobody out: the
// stream itself then tells.
func (s *Service) recheckLogin(ctx context.Context, src *Source, source string, login ProviderLogin, known *ProviderAccount) *ProviderAccount {
	if src.Auth == nil || src.Auth.Type != "xtream" || known == nil || s.o.Now().Sub(known.CheckedAt) < loginRecheckAfter {
		return nil
	}
	auth := *src.Auth
	if login.ID != "primary" {
		auth.Username, auth.Password = login.Username, login.Password
	}
	// One wait for the whole tune, and one for a panel, however many sign-ins it has.
	p := &s.loginPool
	p.mu.Lock()
	at, quiet := p.silent[source]
	p.mu.Unlock()
	left := loginRecheckWait
	tx, _ := ctx.Value(deviceSwitchKey{}).(*deviceSwitch)
	if tx != nil {
		left -= time.Duration(tx.asked.Load())
	}
	var now *ProviderAccount
	var err error
	quiet = quiet && s.o.Now().Sub(at) < loginRecheckAfter
	if !quiet && left < loginRecheckLeast {
		// This tune has waited enough for other providers. It goes on as if this one
		// were silent, but nothing is known of it and nothing is kept.
		again := *known
		again.ActiveConnections, again.CheckedAt = 0, s.o.Now().UTC()
		return &again
	}
	if !quiet {
		began := time.Now()
		ask, cancel := context.WithTimeout(ctx, left)
		now, _, err = newXtreamAPI(s, &auth).account(ask, s.o.Now())
		cancel()
		if tx != nil {
			tx.asked.Add(int64(time.Since(began)))
		}
		if ctx.Err() != nil {
			return nil
		}
		p.mu.Lock()
		if now != nil || errors.Is(err, errPanelRefused) {
			delete(p.silent, source)
		} else {
			if p.silent == nil {
				p.silent = map[string]time.Time{}
			}
			p.silent[source] = s.o.Now()
		}
		p.mu.Unlock()
	}
	if errors.Is(err, errPanelRefused) || now != nil && err != nil {
		s.noteLoginAnswer(source, login.ID, auth, now, 0, err)
		return nil // the sign-in has ended meanwhile
	}
	if now == nil {
		s.o.Logger.Debug("livetv: provider did not say how many connections are open", "source", source)
		again := *known
		again.ActiveConnections, again.CheckedAt = 0, s.o.Now().UTC()
		now = &again
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.accounts == nil {
		p.accounts = map[string]*ProviderAccount{}
	}
	if p.who[source+"\x00"+login.ID] == loginWho(&auth, "") {
		p.accounts[source+"\x00"+login.ID] = now
	}
	return now
}

type loginLease struct {
	source, login, accountID, key, holder, raw string
	slot, limit, refs, number                  int
	headers                                    http.Header
	lost                                       atomic.Bool
	served                                     atomic.Bool // the provider has delivered on it
	label                                      string
	grants                                     map[*inputGrant]struct{}
	onLost                                     context.CancelFunc
	sole                                       bool // the source's only sign-in (claimSole)

	// The hold on the line (line_lease.go).
	s         *Service
	ctx       context.Context // ends with the right to the line
	cancel    context.CancelFunc
	unhook    func() bool
	timer     *time.Timer
	guard     atomic.Pointer[lineGuard]
	ends      time.Time // the place counts until then at least, by the last saved write
	promise   time.Time // the other servers keep it until then (keepPromised)
	due       time.Time // the next renewal
	recorders int       // recordings that keep it between two starts
	failing   bool      // a run of failed renewals is told once
	job       *jobHold  // set for the place of a recording job, not of a line (job_place.go)
}

// pooled reports the place of one of several sign-ins, whose refusals, pacing and
// names a stream follows. The place of a source's only sign-in is just the proof
// of who reads it.
func (l *loginLease) pooled() bool { return l != nil && !l.sole }

// LoginPlaceFor is how long a stream's place at its provider is kept without
// being renewed, while no other server is there to take the stream over soon.
// No other server uses the connection before that.
const LoginPlaceFor = 45 * time.Second

// One local shared input holds one database slot, however many viewers join.
// Different nodes atomically compete for the same bounded set of slots.
func (s *Service) leaseLogin(ctx context.Context, source, raw string, headers http.Header) (*loginLease, error) {
	e, err := s.sourceEntry(ctx, source)
	if err != nil {
		return nil, err
	}
	return s.leaseLoginFor(ctx, e, source, raw, headers, providerInputKey(raw, headers, nil))
}

func (s *Service) leaseLoginFor(ctx context.Context, e authEntry, source, raw string, headers http.Header, inputKey string) (*loginLease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	pooled := e.pool != nil && (e.pool.LoginPool || len(e.pool.Logins) > 0)
	// A single sign-in takes a place too where there are other servers, which must
	// know that this one still reads before they read its channel.
	if !pooled && (s.o.Node == "" || !e.exists) {
		return nil, nil
	}
	p := &s.loginPool
	key := source + "\x00" + inputKey
	if pooled {
		p.know(source, e)
	}
	for {
		p.mu.Lock()
		p.initLocked()
		if l := p.live[key]; l != nil && !l.lost.Load() {
			l.refs++
			p.mu.Unlock()
			return l, nil
		}
		if pending := p.claiming[key]; pending != nil {
			p.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-pending:
				continue
			}
		}
		done := make(chan struct{})
		p.claiming[key] = done
		p.mu.Unlock()
		defer func() {
			p.mu.Lock()
			delete(p.claiming, key)
			close(done)
			p.mu.Unlock()
		}()
		break
	}
	if !pooled {
		return s.claimSole(ctx, e, source, key, raw, headers)
	}
	src := e.pool
	l, ended, err := s.claimLogin(ctx, src, source, raw, headers, key, e.gap)
	if len(ended) > 0 && err != nil && s.loginRenewed(ctx, source, ended) {
		// A renewal can share a clock tick with the refusal. On a tie
		// newestLocked keeps the source snapshot, so read the one the
		// panel answer just updated before retrying the claim.
		fresh, readErr := s.sourceEntry(ctx, source)
		if readErr != nil {
			return nil, readErr
		}
		if fresh.pool == nil {
			return nil, err
		}
		p.know(source, fresh)
		l, _, err = s.claimLogin(ctx, fresh.pool, source, raw, headers, key, fresh.gap)
	}
	return l, err
}

// claimSole takes the place of a source's only sign-in. No other server takes the
// stream over while it holds. It counts against the source's own limit and limits
// nothing where that is unknown; what the panel counts is left to the provider.
func (s *Service) claimSole(ctx context.Context, e authEntry, source, key, raw string, headers http.Header) (*loginLease, error) {
	identity := "primary"
	if e.auth != nil && e.auth.Type == "xtream" {
		identity = e.auth.Username
	}
	login, limit := tapKey(identity, nil), cmp.Or(e.limit, math.MaxInt32)
	if l := recorderOf(ctx).moveLogin(source, login, key, raw, headers); l != nil {
		return l, nil
	}
	if err := s.askHolders(ctx, source, login, map[string]bool{}); err != nil {
		return nil, err
	}
	holder, span := s.newHolder(), s.placeSpan(ctx)
	slot, _, claimed, err := s.claimLoginSlot(ctx, source, login, holder, nil, limit, 0, span)
	if err != nil {
		return nil, err
	}
	if slot < 0 {
		return nil, ErrProviderBusy
	}
	claimed, held, err := s.freshPlace(ctx, holder, claimed, span)
	if err != nil {
		return nil, err
	}
	if !held {
		return nil, ErrProviderBusy
	}
	l := &loginLease{source: source, login: login, accountID: "primary", key: key, holder: holder, slot: slot, limit: limit, sole: true, refs: 1, raw: raw, headers: headers.Clone(), grants: map[*inputGrant]struct{}{}}
	s.holdPlace(l, claimed, span)
	return l, nil
}

// freshPlace writes a place again before anything is read on it, when a slow
// database answered its claim with much of the guard gone. held is false when
// somebody else has it by then.
func (s *Service) freshPlace(ctx context.Context, holder string, claimed time.Time, span time.Duration) (_ time.Time, held bool, _ error) {
	if time.Since(claimed) <= (span-placeGuardMargin)/2 {
		return claimed, true, nil
	}
	claimed = time.Now()
	written, err := s.extendPlaces(ctx, s.o.DB, []string{holder}, span)
	return claimed, slices.Contains(written, holder), err
}

// claimLogin takes a place at the first sign-in that has one. ended names those the
// provider reports disabled or expired.
func (s *Service) claimLogin(ctx context.Context, src *Source, source, raw string, headers http.Header, key string, gap time.Duration) (_ *loginLease, ended []string, _ error) {
	p := &s.loginPool
	candidates := append([]ProviderLogin{{ID: "primary", Account: src.Account}}, src.Logins...)
	now := time.Now()
	p.mu.Lock()
	for key, until := range p.failed {
		if !now.Before(until) {
			delete(p.failed, key)
			delete(p.full, key)
		}
	}
	p.mu.Unlock()
	// refused counts the logins that refused this very stream, and other the
	// rest that haven't ended. Only when every login has is the account the
	// reason, and the tune says so instead of "all connections in use".
	refused, other := 0, 0
	asked := map[string]bool{} // the servers asked for their places (askHolders)
	recording, order := recorderOf(ctx), p.loginOrder(source, candidates, now, gap)
	slices.SortStableFunc(order, func(a, b int) int {
		return recording.keptLast(source, candidates[a].ID) - recording.keptLast(source, candidates[b].ID)
	})
	for _, index := range order {
		candidate := candidates[index]
		if strings.HasPrefix(raw, "vod:") && candidate.ID != "primary" {
			continue
		}
		account := source + "\x00" + candidate.ID
		a := p.newest(account, candidate.Account)
		if !accountUsableAt(a, now) {
			ended = append(ended, candidate.ID)
			continue
		}
		if slices.Contains(refusedLogins(ctx), candidate.ID) {
			refused++
			continue
		}
		if ctx.Value(lineTurnKey{}) == nil && p.resting(account, key, now) { // at its turn a full one is asked
			other++
			continue
		}
		other++
		if p.refusedStart(ctx, account, key) {
			continue
		}
		target := raw
		h := headers.Clone()
		if candidate.ID != "primary" {
			if src.Auth != nil && src.Auth.Type == "xtream" {
				// Only the primary login's exact stream path may be rewritten.
				if urlOrigin(raw) != urlOrigin(src.Auth.Server) {
					continue
				}
				prefix := strings.TrimRight(src.Auth.Server, "/") + "/live/" + url.PathEscape(src.Auth.Username) + "/" + url.PathEscape(src.Auth.Password) + "/"
				if !strings.HasPrefix(raw, prefix) {
					continue
				}
				target = strings.TrimRight(src.Auth.Server, "/") + "/live/" + url.PathEscape(candidate.Username) + "/" + url.PathEscape(candidate.Password) + "/" + strings.TrimPrefix(raw, prefix)
			} else {
				streamKey := tapKey(raw, nil)
				var sealed string
				if err := s.o.DB.QueryRowContext(ctx, `SELECT url FROM livetv_login_streams WHERE source_id=`+guideStorageParam()+` AND login_id=? AND stream_key=?`, source, candidate.ID, streamKey).Scan(&sealed); err != nil {
					if errors.Is(err, sql.ErrNoRows) {
						continue
					}
					return nil, nil, err
				}
				var er error
				target, _, er = config.OpenWith(s.o.Sealer, sealed, "livetv_login_streams", source, candidate.ID, streamKey)
				if er != nil {
					return nil, nil, er
				}
				h = http.Header{}
			}
		}
		identity := candidate.PlaylistURL
		if src.Auth != nil && src.Auth.Type == "xtream" {
			identity = candidate.Username
			if candidate.ID == "primary" {
				identity = src.Auth.Username
			}
		} else if candidate.ID == "primary" {
			identity = src.PlaylistURL
			if identity == "" {
				identity = "primary"
			}
		}
		slotLogin := tapKey(identity, nil)
		if l := recording.moveLogin(source, slotLogin, key, target, h); l != nil {
			return l, nil, nil
		}
		limit := loginLimit(a)
		unmanaged := 0
		if candidate.ID == "primary" {
			r := &s.inputRelay.taps
			r.mu.Lock()
			unmanaged = r.unmanagedInUseLocked(source) + r.external[source]
			r.mu.Unlock()
		}
		if err := s.askHolders(ctx, source, slotLogin, asked); err != nil {
			return nil, nil, err
		}
		holder, span := s.newHolder(), s.placeSpan(ctx)
		slot, reported, claimed, err := s.claimLoginSlot(ctx, source, slotLogin, holder, a, limit, unmanaged, span)
		if err == nil && slot < 0 && reported {
			if a = s.recheckLogin(ctx, src, source, candidate, a); a != nil {
				slot, _, claimed, err = s.claimLoginSlot(ctx, source, slotLogin, holder, a, limit, unmanaged, span)
			} else if !accountUsableAt(p.newest(account, nil), now) {
				ended, other = append(ended, candidate.ID), other-1
			}
		}
		if err != nil {
			return nil, nil, err
		}
		if slot >= 0 {
			claimed, held, err := s.freshPlace(ctx, holder, claimed, span)
			if err != nil {
				return nil, nil, err
			}
			if !held {
				continue
			}
			label := providerLoginLabel(src, candidate)
			// Several accounts can share the same host or masked prefix.
			number := 0
			for _, other := range candidates {
				if other.ID != candidate.ID && providerLoginLabel(src, other) == label {
					number = index + 1
					break
				}
			}
			l := &loginLease{number: number, source: source, login: slotLogin, accountID: candidate.ID, key: key, holder: holder, slot: slot, limit: limit, label: label, refs: 1, raw: target, headers: h, grants: map[*inputGrant]struct{}{}}
			s.holdPlace(l, claimed, span)
			return l, nil, nil
		}
	}
	if refused > 0 && other == 0 {
		return nil, ended, errLoginsRefused
	}
	if len(ended) > 0 && other == 0 {
		return nil, ended, ErrProviderAccountInactive
	}
	return nil, ended, ErrProviderBusy
}

// Count and claim in the same transaction so different inputs and nodes
// cannot both consume the last slot when some capacity is reserved.
//
// full tells that only the provider's own count left no slot. The place is
// written for span and counts from claimed: after the wait for the lock, and no
// later than the row.
func (s *Service) claimLoginSlot(ctx context.Context, source, login, holder string, account *ProviderAccount, limit, unmanaged int, span time.Duration) (slot int, full bool, claimed time.Time, err error) {
	tx, err := s.o.DB.BeginTx(ctx, nil)
	if err != nil {
		return -1, false, claimed, err
	}
	defer tx.Rollback()
	if err := store.LockKey(ctx, store.DialectOf(s.o.DB), tx, "livetv-login:"+source+":"+login); err != nil {
		return -1, false, claimed, err
	}
	now := time.Now()
	if s.o.Node != "" && store.DialectOf(s.o.DB) == store.Postgres {
		ms, err := store.ClockMillis(ctx, store.Postgres, tx)
		if err != nil {
			return -1, false, claimed, err
		}
		now = time.UnixMilli(ms)
	}
	renewed, err := s.renewRunOut(ctx, tx, source, login, now)
	if err != nil {
		return -1, false, claimed, err
	}
	if err := s.renewPromised(ctx, tx, source, login); err != nil {
		return -1, false, claimed, err
	}
	commit := func() error {
		err := tx.Commit()
		if err == nil {
			renewed()
		}
		return err
	}
	var ours, reportedOurs int
	var reported int
	var checkedAt int64
	if account != nil {
		reported = min(account.ActiveConnections, limit)
		checkedAt = account.CheckedAt.UnixMilli()
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*), COUNT(CASE WHEN claimed_ms>0 AND claimed_ms<? THEN 1 END) FROM livetv_login_slots WHERE source_id=? AND login_id=? AND until_ms>?`, checkedAt, source, login, now.UnixMilli()).Scan(&ours, &reportedOurs); err != nil {
		return -1, false, claimed, err
	}
	// A claim made after the panel check cannot be part of its count.
	if ours+max(unmanaged, reported-reportedOurs) >= limit {
		return -1, ours+unmanaged < limit, claimed, commit()
	}
	claimed = time.Now()
	end, until := "?", claimed.Add(span).UnixMilli()
	if s.o.Node != "" && store.DialectOf(s.o.DB) == store.Postgres {
		end, until = store.ClockMillisSQL(store.Postgres)+"+?", span.Milliseconds()
	}
	for slot = 0; slot < limit; slot++ {
		result, err := tx.ExecContext(ctx, `INSERT INTO livetv_login_slots(source_id,login_id,slot,holder,until_ms,claimed_ms) VALUES(?,?,?,?,`+end+`,?) ON CONFLICT(source_id,login_id,slot) DO UPDATE SET holder=excluded.holder,until_ms=excluded.until_ms,claimed_ms=excluded.claimed_ms WHERE livetv_login_slots.until_ms<=?`, source, login, slot, holder, until, now.UnixMilli(), now.UnixMilli())
		if err != nil {
			return -1, false, claimed, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return -1, false, claimed, err
		}
		if n != 0 {
			return slot, false, claimed, commit()
		}
	}
	return -1, false, claimed, commit()
}

func (s *Service) alone() bool { return s.o.Alone == nil || s.o.Alone() }

// renewRunOut takes back the places of the streams that run here in the
// transaction of a new claim, which would count them as free: they run out while
// the database is away from a server that nobody else could take them from, or
// that was promised them. renewed is for after the commit.
func (s *Service) renewRunOut(ctx context.Context, tx *sql.Tx, source, login string, now time.Time) (renewed func(), err error) {
	open := s.unshared()
	var out []*loginLease
	var holders []string
	s.loginPool.mu.Lock()
	for _, l := range s.loginPool.live {
		if l.source == source && l.login == login && !l.lost.Load() && !now.Before(l.ends) && (open || l.guard.Load().valid(time.Now())) {
			out, holders = append(out, l), append(holders, l.holder)
		}
	}
	s.loginPool.mu.Unlock()
	start := time.Now()
	held, err := s.extendPlaces(ctx, tx, holders, LoginPlaceFor)
	if err != nil {
		return nil, err
	}
	return func() {
		s.loginPool.mu.Lock()
		defer s.loginPool.mu.Unlock()
		for _, l := range out {
			if end := start.Add(LoginPlaceFor); slices.Contains(held, l.holder) && !l.lost.Load() && l.ends.Before(end) {
				l.ends = end
				s.guardLocked(l)
			}
		}
	}, nil
}

func (s *Service) releaseLogin(l *loginLease) {
	if l == nil {
		return
	}
	p := &s.loginPool
	p.mu.Lock()
	l.refs--
	if l.refs > 0 {
		p.mu.Unlock()
		return
	}
	if p.live[l.key] == l {
		delete(p.live, l.key)
	}
	account := l.source + "\x00" + l.accountID
	if l.served.Load() {
		p.noteEndLocked(account, time.Now())
	}
	r := p.refused[account]
	room := (p.full[account] > 0 || !r.full.IsZero()) && !l.lost.Load()
	if room {
		delete(p.failed, account)
		delete(p.full, account)
		if r.full = (time.Time{}); r.key != "" {
			p.refused[account] = r
		}
	}
	p.mu.Unlock()
	if room {
		s.bumpHealthRevision()
	}
	l.cancel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// A failed delete or abrupt restart leaves the holder fenced until
	// the last 45-second lease expires. No startup sweep takes live slots
	// away from another process.
	_, _ = s.o.DB.ExecContext(ctx, `DELETE FROM livetv_login_slots WHERE source_id=? AND login_id=? AND slot=? AND holder=?`, l.source, l.login, l.slot, l.holder)
}

// setLoginAside gives a sign-in the provider refused to no new stream for a
// while. Streams that run on it go on. A full one is free again as soon as one of
// them ends.
func (s *Service) setLoginAside(l *loginLease, pause time.Duration, full bool) {
	if l == nil {
		return
	}
	until := time.Now().Add(pause)
	p := &s.loginPool
	p.mu.Lock()
	account := l.source + "\x00" + l.accountID
	p.failed[account] = until
	delete(p.full, account)
	if full {
		p.full[account] = pause
	}
	l.lost.Store(true)
	for g := range l.grants {
		g.cancel()
	}
	p.mu.Unlock()
	s.bumpHealthRevision()
	s.noteHealthExpiry(until)
}

// An expired primary must not disable healthy additional accounts. Keep its
// last successful lineup and guide; never import another login's channels.
func (s *Service) cachedPrimaryLineup(ctx context.Context, src *Source, cause error) (Fetched, error) {
	old, err := s.storedSourceByID(ctx, src.ID)
	same := err == nil && old.PlaylistURL == src.PlaylistURL
	if src.Auth != nil && src.Auth.Type == "xtream" {
		same = err == nil && old.Auth != nil && old.Auth.Username == src.Auth.Username && old.Auth.Password == src.Auth.Password && old.Auth.Server == src.Auth.Server
	}
	if !same {
		return Fetched{}, cause
	}
	src.ArchiveTimezone = old.ArchiveTimezone
	if src.Account == nil {
		src.Account = old.Account // nothing new is known of the sign-in
	}
	rows, err := s.o.DB.QueryContext(ctx, `SELECT data FROM livetv_channels WHERE `+store.JSONText(store.DialectOf(s.o.DB), "data", "sourceId")+`=?`, src.ID)
	if err != nil {
		return Fetched{}, err
	}
	var cs []Channel
	for rows.Next() {
		var b []byte
		var c Channel
		if err = rows.Scan(&b); err == nil {
			err = json.Unmarshal(b, &c)
		}
		if err != nil {
			rows.Close()
			return Fetched{}, err
		}
		cs = append(cs, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return Fetched{}, err
	}
	if len(cs) == 0 {
		return Fetched{}, cause
	}
	guide := XMLGuide{Channels: map[string]Channel{}}
	for _, c := range cs {
		guide.Channels[c.GuideID] = c
	}
	form, err := s.guideForm(ctx)
	if err != nil {
		return Fetched{}, err
	}
	rows, err = s.o.DB.QueryContext(ctx, `SELECT `+form.guide()+`,`+form.data()+` FROM `+form.sourceRows(), src.ID)
	if err != nil {
		return Fetched{}, err
	}
	for rows.Next() {
		var b []byte
		var p Programme
		var channel string
		if err = rows.Scan(&channel, &b); err == nil {
			err = decodeAiring(b, &p)
		}
		if err != nil {
			rows.Close()
			return Fetched{}, err
		}
		p.ChannelID = channel
		guide.Programmes = append(guide.Programmes, p)
	}
	err = rows.Err()
	rows.Close()
	src.Groups = old.Groups
	return Fetched{Channels: cs, Guide: guide, ProviderNumbers: true, cachedLineup: true}, err
}
