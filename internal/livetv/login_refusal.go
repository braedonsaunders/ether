package livetv

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A provider answers 401 or 403 for many reasons: the sign-in is full, this one
// channel isn't in the package, or the account has ended. Only an Xtream panel can
// say which, so a refused stream alone never writes a sign-in off. It is only asked
// last for a while, and that is forgotten with the process.

const (
	// refusedLoginLast is how long a sign-in that refused a stream is tried after the
	// others.
	refusedLoginLast = time.Minute
	// refusalAnswerWait is how long a viewer without a sign-in waits for what the
	// panel says. The question itself goes on, and the next one gets its answer.
	refusalAnswerWait = 2 * time.Second
)

// errPanelRefused is an Xtream panel that answers and doesn't know the sign-in.
var errPanelRefused = errors.New("the Xtream panel refused this username and password")

// errLoginsRefused is a tune whose sign-ins have all refused its stream.
var errLoginsRefused = errors.New("livetv: every sign-in refused this stream")

// loginRefusal is the last stream a sign-in refused.
type loginRefusal struct {
	key  string    // the stream
	at   time.Time // when, by the clock of the panel's answers
	last time.Time // the sign-in is tried after the others until then
	full time.Time // it had no room, so this stream isn't asked of it until then
}

// loginAnswer is one question to a panel about a sign-in.
type loginAnswer struct {
	at   time.Time
	done chan struct{}
}

type refusedLoginsKey struct{}

// afterRefusal names a sign-in that refused the stream of this tune, so that the tune
// asks each of them once.
func (p *loginPool) afterRefusal(ctx context.Context, l *loginLease) context.Context {
	if start, _ := ctx.Value(startRefusalsKey{}).(*startRefusals); start != nil {
		account := l.source + "\x00" + l.accountID
		p.mu.Lock()
		if p.refused[account].full.IsZero() {
			if start.at == nil {
				start.at = map[string]time.Time{}
			}
			start.at[account+"\x00"+l.key] = time.Now()
		}
		p.mu.Unlock()
	}
	return context.WithValue(ctx, refusedLoginsKey{}, append(slices.Clip(refusedLogins(ctx)), l.accountID))
}

// startRefusals are the sign-ins that refused a stream while nothing of ours ran or had
// just ended on them. A start of a channel can ask more than once, for a line that is
// closing, and these have none.
type startRefusals struct {
	at map[string]time.Time // under loginPool.mu
}

type startRefusalsKey struct{}

func withStartRefusals(ctx context.Context) context.Context {
	return context.WithValue(ctx, startRefusalsKey{}, &startRefusals{})
}

// refusedStart reports a sign-in that this start needn't ask again.
func (p *loginPool) refusedStart(ctx context.Context, account, key string) bool {
	start, _ := ctx.Value(startRefusalsKey{}).(*startRefusals)
	if start == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	at := start.at[account+"\x00"+key]
	return !at.IsZero() && time.Since(at) < fullLoginPause && !p.ended[account].After(at)
}

func refusedLogins(ctx context.Context) []string {
	ids, _ := ctx.Value(refusedLoginsKey{}).([]string)
	return ids
}

func refusedStatus(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden
}

// know drops what is remembered of a sign-in whose name, password or address has
// changed since. Every node does so when it next uses the source.
func (p *loginPool) know(source string, e authEntry) {
	auth, playlist, logins := e.auth, "", []ProviderLogin(nil)
	if e.pool != nil {
		playlist, logins = e.pool.PlaylistURL, e.pool.Logins
		if auth == nil {
			auth = e.pool.Auth
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.who == nil {
		p.who = map[string]string{}
	}
	note := func(account, who string) {
		key := source + "\x00" + account
		if before, ok := p.who[key]; ok && before != who {
			delete(p.accounts, key)
			delete(p.asked, key)
			delete(p.refused, key)
			delete(p.failed, key)
			delete(p.full, key)
		}
		p.who[key] = who
	}
	note("primary", loginWho(auth, playlist))
	for _, l := range logins {
		if a, ok := loginAuth(e, l.ID); ok {
			note(l.ID, loginWho(&a, ""))
		} else {
			note(l.ID, l.PlaylistURL)
		}
	}
}

func loginWho(auth *SourceAuth, playlist string) string {
	if auth == nil || auth.Type != "xtream" {
		return playlist
	}
	return auth.Server + "\x00" + auth.Username + "\x00" + auth.Password
}

// loginRefused is what follows when the provider answers 401 or 403 for a stream,
// whichever way it was opened. l is nil for a source without further sign-ins; pause
// is what the caller knows of the provider having no room.
func (s *Service) loginRefused(l *loginLease, source string, status int, pause time.Duration) {
	if !l.pooled() {
		l = nil // a single sign-in's place says nothing about the sign-in
	}
	account, stream := "primary", ""
	if l != nil {
		source, account, stream = l.source, l.accountID, l.key
	}
	key, p, now := source+"\x00"+account, &s.loginPool, time.Now()
	p.mu.Lock()
	if l != nil {
		pause = cmp.Or(pause, p.fullPauseLocked(l, now))
	}
	before := p.refused[key]
	r := loginRefusal{key: stream, at: s.o.Now(), last: now.Add(refusedLoginLast)}
	if pause > 0 {
		r.full = now.Add(pause)
	}
	if p.refused == nil {
		p.refused = map[string]loginRefusal{}
	}
	p.refused[key] = r
	p.mu.Unlock()
	switch {
	case l == nil:
	case pause > 0 && pause <= endedLoginPause || pause > 0 && before.key != stream && now.Before(before.full):
		// A stream has just ended on it, or it refused another channel too.
		s.setLoginAside(l, pause, true)
	default:
		s.loseLogin(l)
	}
	if pause == 0 {
		s.askLogin(source, account, status, loginRecheckAfter)
	}
}

// loginServed notes a stream the provider delivers. When the panel has called its
// sign-in ended, that was wrong or is over: it is asked again.
func (s *Service) loginServed(l *loginLease, source string) {
	account := "primary"
	if l != nil {
		l.served.Store(true)
		source, account = l.source, l.accountID
	}
	if source != "" {
		go s.askEndedLogin(source, account) // the stream waits for no database
	}
}

func (s *Service) askEndedLogin(source, account string) {
	ctx, cancel := context.WithTimeout(s.serviceContext(), loginRecheckWait)
	defer cancel()
	entry, err := s.sourceEntry(ctx, source)
	if err != nil {
		return
	}
	s.loginPool.know(source, entry)
	said := entry.account
	if account != "primary" && entry.pool != nil {
		for _, login := range entry.pool.Logins {
			if login.ID == account {
				said = login.Account
			}
		}
	}
	if !accountUsableAt(s.loginPool.newest(source+"\x00"+account, said), s.o.Now()) {
		s.askLogin(source, account, 0, 0)
	}
}

// loginRenewed asks the panel about sign-ins it called ended, for a viewer who has
// found no other, and reports whether one works again.
func (s *Service) loginRenewed(ctx context.Context, source string, ended []string) bool {
	type question struct {
		account string
		done    <-chan struct{}
	}
	var asked []question
	for _, account := range ended {
		if done := s.askLogin(source, account, 0, loginRecheckAfter); done != nil {
			asked = append(asked, question{account, done})
		}
	}
	timer := time.NewTimer(refusalAnswerWait)
	defer timer.Stop()
	for _, q := range asked {
		select {
		case <-q.done:
		case <-timer.C:
			timer.Reset(0)
		case <-ctx.Done():
			return false
		}
		if accountUsableAt(s.loginPool.newest(source+"\x00"+q.account, &ProviderAccount{Status: "Disabled"}), s.o.Now()) {
			return true
		}
	}
	return false
}

// fullPauseLocked is tapRegistry.fullPause for streams that hold no connection the
// taps see, such as a playlist read again and again.
func (p *loginPool) fullPauseLocked(l *loginLease, now time.Time) time.Duration {
	account := l.source + "\x00" + l.accountID
	if ended := p.ended[account]; !ended.IsZero() && now.Sub(ended) < 10*time.Second {
		return endedLoginPause
	}
	for _, other := range p.live {
		if other != l && other.source == l.source && other.accountID == l.accountID && other.served.Load() && !other.lost.Load() {
			return fullLoginPause
		}
	}
	if ended := p.ended[account]; !ended.IsZero() && now.Sub(ended) < 30*time.Second {
		return fullLoginPause
	}
	return 0
}

// loseLogin takes a refused stream off its sign-in. Others on it go on.
func (s *Service) loseLogin(l *loginLease) {
	s.loginPool.mu.Lock()
	defer s.loginPool.mu.Unlock()
	l.lost.Store(true)
	for g := range l.grants {
		g.cancel()
	}
}

// askLogin asks the panel of an Xtream source what it says of a sign-in, without
// making anybody wait, unless it was asked less than least ago. The channel it returns
// is closed when that is known. A playlist has nothing to ask: nil.
func (s *Service) askLogin(source, account string, status int, least time.Duration) <-chan struct{} {
	ctx, cancel := context.WithTimeout(s.serviceContext(), loginRecheckWait)
	entry, err := s.sourceEntry(ctx, source)
	auth, known := loginAuth(entry, account)
	if err != nil || !known {
		cancel()
		return nil
	}
	key, now := source+"\x00"+account, time.Now()
	p := &s.loginPool
	p.know(source, entry)
	p.mu.Lock()
	defer p.mu.Unlock()
	if a := p.asked[key]; a != nil {
		answered := false
		select {
		case <-a.done:
			answered = true
		default:
		}
		if !answered || now.Sub(a.at) < least {
			cancel()
			return a.done
		}
	}
	if p.asked == nil {
		p.asked = map[string]*loginAnswer{}
	}
	a := &loginAnswer{at: now, done: make(chan struct{})}
	p.asked[key] = a
	go func() {
		defer cancel()
		defer close(a.done)
		acct, _, err := newXtreamAPI(s, &auth).account(ctx, s.o.Now())
		s.noteLoginAnswer(source, account, auth, acct, status, err)
	}()
	return a.done
}

// loginAuth is what signs an Xtream source's sign-in in.
func loginAuth(entry authEntry, account string) (SourceAuth, bool) {
	auth := entry.auth
	if auth == nil && entry.pool != nil {
		auth = entry.pool.Auth
	}
	if auth == nil || auth.Type != "xtream" {
		return SourceAuth{}, false
	}
	a := *auth
	if account == "primary" {
		return a, true
	}
	if entry.pool != nil {
		for _, l := range entry.pool.Logins {
			if l.ID == account {
				a.Username, a.Password = l.Username, l.Password
				return a, true
			}
		}
	}
	return SourceAuth{}, false
}

// noteLoginAnswer keeps what a panel said of a sign-in. No answer says nothing. When
// a sign-in has ended, or works again, the source is told, and an ended one goes to
// the owner.
func (s *Service) noteLoginAnswer(source, account string, auth SourceAuth, acct *ProviderAccount, status int, err error) {
	if errors.Is(err, errPanelRefused) {
		acct = &ProviderAccount{Status: "Disabled", CheckedAt: s.o.Now().UTC()}
	}
	if acct == nil {
		return
	}
	p := &s.loginPool
	p.mu.Lock()
	if p.accounts == nil {
		p.accounts = map[string]*ProviderAccount{}
	}
	current := p.who[source+"\x00"+account] == loginWho(&auth, "")
	if current {
		p.accounts[source+"\x00"+account] = acct
	}
	p.mu.Unlock()
	if !current {
		return // the owner has changed the sign-in meanwhile
	}
	if !s.saveLoginAnswer(source, account, auth, *acct, errors.Is(err, errPanelRefused)) {
		return
	}
	s.bumpHealthRevision()
	if !accountUsableAt(acct, s.o.Now()) {
		if account == "primary" {
			account = ""
		}
		s.emitProviderAuthFailed(source, "", account, status, err)
	}
}

// saveLoginAnswer writes it to the source when the sign-in has ended or works again,
// and reports whether it did. Nothing is written when the owner has changed the
// sign-in meanwhile.
func (s *Service) saveLoginAnswer(source, account string, auth SourceAuth, now ProviderAccount, unknown bool) bool {
	ctx, cancel := context.WithTimeout(s.serviceContext(), 2*time.Second)
	defer cancel()
	tx, err := s.o.DB.BeginTx(ctx, nil)
	if err != nil {
		return false
	}
	defer tx.Rollback()
	if s.lockChannelWriter(ctx, tx) != nil || s.lockSourceEdits(ctx, tx, []string{source}) != nil {
		return false
	}
	var before []byte
	if err := tx.QueryRowContext(ctx, `SELECT data FROM livetv_sources WHERE id=?`, source).Scan(&before); err != nil {
		return false
	}
	src, _, err := s.decodeSource(before)
	if err != nil || src.Auth == nil {
		return false
	}
	stored, note := &src.Account, (*string)(nil)
	user, pass := src.Auth.Username, src.Auth.Password
	if account != "primary" {
		i := slices.IndexFunc(src.Logins, func(l ProviderLogin) bool { return l.ID == account })
		if i < 0 {
			return false
		}
		l := &src.Logins[i]
		stored, note, user, pass = &l.Account, &l.Error, l.Username, l.Password
	}
	at := s.o.Now()
	if user != auth.Username || pass != auth.Password || src.Auth.Server != auth.Server ||
		accountUsableAt(*stored, at) == accountUsableAt(&now, at) {
		return false
	}
	if *stored != nil && now.MaxConnections == 0 {
		now.MaxConnections = (*stored).MaxConnections
	}
	*stored = &now
	if note != nil {
		*note = ""
		if unknown {
			*note = loginRefusedNote
		}
	}
	after, err := s.encodeSource(src)
	if err != nil {
		return false
	}
	res, err := tx.ExecContext(ctx, `UPDATE livetv_sources SET data=? WHERE id=? AND CAST(data AS TEXT)=?`, after, source, string(before))
	if err != nil {
		return false
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 || tx.Commit() != nil {
		return false
	}
	s.forgetSourceAuth(source)
	return true
}

// loginRefusedNote is what the source shows of a further sign-in the panel doesn't know.
const loginRefusedNote = "login refused"

// forgetGuessedLogins opens the sign-ins that earlier versions wrote off without the
// provider having said so. What it did say stays.
func forgetGuessedLogins(src *Source) {
	forget := func(a *ProviderAccount) bool {
		if a == nil || !a.Inferred {
			return false
		}
		a.Status, a.Inferred = "", false
		return true
	}
	forget(src.Account)
	for i := range src.Logins {
		if l := &src.Logins[i]; forget(l.Account) && l.Error == loginRefusedNote {
			l.Error = ""
		}
	}
}

// loginOrder is the order in which a tune asks the sign-ins: one that has just
// refused a stream, or wasn't read at the last import, after the others, and so
// one that would have to be waited for, its lines taken until a moment ago (newStreamAt).
func (p *loginPool) loginOrder(source string, logins []ProviderLogin, now time.Time, gap time.Duration) []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	order := make([]int, len(logins))
	late := make([]bool, len(logins))
	for i, l := range logins {
		order[i] = i
		account := source + "\x00" + l.ID
		free := p.freeAtLocked(source, l.ID, nil, loginLimit(p.newestLocked(account, l.Account)), gap, now)
		late[i] = l.Error != "" || now.Before(p.refused[account].last) || free.After(now)
	}
	slices.SortStableFunc(order, func(a, b int) int {
		switch {
		case late[a] == late[b]:
			return 0
		case late[b]:
			return -1
		}
		return 1
	})
	return order
}

// playing reports a channel that plays on a sign-in of source.
func (p *loginPool) playing(source string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, l := range p.live {
		if l.source == source && !strings.HasPrefix(l.raw, "vod:") {
			return true
		}
	}
	return false
}

// resting reports a sign-in without room, for every stream or for this one.
func (p *loginPool) resting(account, key string, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	r := p.refused[account]
	return now.Before(p.failed[account]) || r.key == key && now.Before(r.full)
}

// streamsOn counts our streams on a sign-in, with one that its provider may still count.
func (p *loginPool) streamsOn(source, account string) (n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, l := range p.live {
		if l.source == source && l.accountID == account && l.served.Load() && !l.lost.Load() {
			n++
		}
	}
	if ended := p.ended[source+"\x00"+account]; !ended.IsZero() && time.Since(ended) < heldAfterClose {
		n++
	}
	return n
}

// refusalAnswer is what a viewer hears when every sign-in the tune could ask has
// refused the stream: that the account has ended or is in use elsewhere when the
// panel says so, and otherwise the provider's own answer. Unless every line of a sign-in
// is taken by a stream of ours, a refusal beside one can also be about this channel alone:
// lineInUse knows the channel.
func (s *Service) refusalAnswer(ctx context.Context, source string, refused []string, status int) error {
	timer := time.NewTimer(refusalAnswerWait)
	defer timer.Stop()
	p := &s.loginPool
	ended := len(refused) > 0
	for _, account := range refused {
		key := source + "\x00" + account
		p.mu.Lock()
		asked, r := p.asked[key], p.refused[key]
		p.mu.Unlock()
		if a := p.newest(key, nil); time.Now().Before(r.full) && a != nil && a.MaxConnections > 0 && p.streamsOn(source, account) >= a.MaxConnections {
			return &linesSaid{taken: core.LinesRefused, account: source}
		}
		if asked != nil {
			select {
			case <-asked.done:
			case <-timer.C:
				timer.Reset(0)
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		a := p.newest(key, nil)
		if a == nil {
			ended = false
			continue
		}
		if accountUsableAt(a, s.o.Now()) {
			ended = false
			if a.MaxConnections > 0 && a.ActiveConnections >= a.MaxConnections && !a.CheckedAt.Before(r.at) {
				return &linesSaid{taken: core.LinesProvider, account: source, inUse: a.ActiveConnections, most: a.MaxConnections}
			}
		}
	}
	if ended {
		return ErrProviderAccountInactive
	}
	return providerResponseError(status)
}

// refusingSource is the source whose sign-in a grant's refused stream belongs to.
func (g *inputGrant) refusingSource() string {
	if g.login != nil {
		return g.login.source
	}
	return cmp.Or(g.source, strings.TrimSpace(g.histSrc.AuthSourceID))
}
