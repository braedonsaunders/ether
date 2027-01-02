package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/remote"
	"github.com/braedonsaunders/ether/internal/startup"
)

// What the servers of a cluster ask each other about their Live TV places at the
// providers while one of them can't reach the database (livetv.PromisePlaces), and before
// one takes a place of another that has run out (livetv.ShownPlaces). Question and
// answer are sealed with the key that only the servers of the cluster have, and name
// nothing but the streams' random holders. Anything else sent to this path is an
// unknown address like any other.
const (
	placeQuestionSeal = "live-tv-places-question"
	placeAnswerSeal   = "live-tv-places-answer"

	placeQuestionBody = 64 << 10
	placeQuestionAge  = 30 * time.Second
	placeAskEvery     = 5 * time.Second
	placeAskWait      = 3 * time.Second // for all servers together
	placeAskBriefly   = time.Second     // while somebody waits for a channel
)

type placeQuestion struct {
	From, To, Once string
	At             int64 // ms
	Renew          bool
	Span           time.Duration // how far ahead to write them
	Promise        bool          // or else which of them it still shows
	Places         []string
	Round          *toldRound // the last one of the server that asks
}

// toldRound is a placeRound by its age, for the servers that show Live TV through the
// one that asks. They have no places of their own to ask for.
type toldRound struct{ Asked, Since time.Duration }

type placeAnswer struct {
	Once    string
	Checked bool
	Wrote   time.Duration // how far ahead they were written
	Shown   []string
	Away    bool          // the database can't be reached from here either, and all are promised
	AwayFor time.Duration // and since when
}

// placeRound is the last question to which all other servers said that they can't reach
// the database either. since is from when that was true of all.
type placeRound struct{ asked, since time.Time }

// usedOnce are the questions answered lately, none of which counts twice.
type usedOnce struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

func (u *usedOnce) take(once string, now time.Time) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	for k, at := range u.seen {
		if now.Sub(at) > 2*placeQuestionAge {
			delete(u.seen, k)
		}
	}
	if _, ok := u.seen[once]; ok || once == "" {
		return false
	}
	if u.seen == nil {
		u.seen = map[string]time.Time{}
	}
	u.seen[once] = now
	return true
}

// answerPlaces answers another server of the cluster. It is false, with the request
// as it was, for anything that isn't its question.
func (a *App) answerPlaces(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Path != startup.PlacesPath || r.Method != http.MethodPost || r.ContentLength > placeQuestionBody || !a.clustered() || a.livetv == nil {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, placeQuestionBody))
	rest := r.Body
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(body), rest), rest}
	if err != nil {
		return false
	}
	raw, err := a.cfg.Unseal(placeQuestionSeal, string(body))
	var q placeQuestion
	if err != nil || json.Unmarshal(raw, &q) != nil || q.To != a.cluster.Self().ID || q.From == "" || q.From == q.To {
		return false
	}
	now := time.Now()
	if now.Sub(time.UnixMilli(q.At)).Abs() > placeQuestionAge || !a.placesAnswered.take(q.Once, now) {
		return false
	}
	answer := placeAnswer{Once: q.Once}
	if q.Renew {
		// Extend only existing claims. A successful empty answer tells a
		// thawed worker its line already belongs to someone else.
		ctx, cancel := context.WithTimeout(r.Context(), 500*time.Millisecond)
		held, wrote, err := a.livetv.RenewViewerPlaces(ctx, q.From, q.Places, q.Span)
		cancel()
		if err == nil {
			answer.Checked, answer.Shown, answer.Wrote = true, held, wrote
		} else if r.Context().Err() == nil {
			a.livetv.PromisePlaces(q.From, q.Places)
			answer.Away = true
		}
	} else if !q.Promise {
		answer.Shown = a.livetv.ShownPlaces(q.Places)
	} else if since := a.dbAvail.State().DownSince; !since.IsZero() {
		a.livetv.PromisePlaces(q.From, q.Places)
		answer.Away, answer.AwayFor = true, time.Since(since)
		if told := q.Round; answer.Away && told != nil {
			a.noteRound(&placeRound{asked: now.Add(-told.Asked), since: now.Add(-told.Since)})
		}
	}
	raw, err = json.Marshal(answer)
	if err != nil {
		return false
	}
	sealed, err := a.cfg.Seal(placeAnswerSeal, raw)
	if err != nil {
		return false
	}
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, sealed)
	return true
}

// placeDoors are the addresses a server gave to the cluster. One that has only an
// address by name has it with the certificate of that name.
func placeDoors(n cluster.Node) []string {
	var out []string
	for _, addr := range n.Addrs {
		u, err := url.Parse(addr)
		if err != nil || u.Host == "" {
			continue
		}
		door := u.Scheme + "://" + u.Host
		if ip, _, ok := remote.ParsePlexDirectHost(u.Hostname()); ok {
			door = "http://" + net.JoinHostPort(ip.String(), u.Port())
		}
		if !slices.Contains(out, door) {
			out = append(out, door)
		}
	}
	return out
}

// askPlaceServer asks one server at all its addresses at once. One that only shows
// Live TV has none for the outside and is asked over the private line.
func (a *App) askPlaceServer(ctx context.Context, n cluster.Node, question placeQuestion) (placeAnswer, bool) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	doors, way := placeDoors(n), http.RoundTripper(placeWay)
	if guard := a.deployment.getGuard(); len(doors) == 0 && n.InternalAddress != "" && guard != nil {
		endpoint, tr, err := a.privateTransport(ctx, guard, n, true)
		if err != nil {
			return placeAnswer{}, false
		}
		defer tr.CloseIdleConnections()
		doors, way = []string{endpoint.Scheme + "://" + endpoint.Host}, tr
	}
	answers := make(chan *placeAnswer, len(doors))
	for _, door := range doors {
		go func() { answers <- a.askPlaceDoor(ctx, way, door, n.ID, question) }()
	}
	for range doors {
		if answer := <-answers; answer != nil {
			return *answer, true
		}
	}
	return placeAnswer{}, false
}

func (a *App) askPlaceDoor(ctx context.Context, way http.RoundTripper, door, node string, q placeQuestion) *placeAnswer {
	q.From, q.To, q.Once, q.At = a.cluster.Self().ID, node, rand.Text(), time.Now().UnixMilli()
	if r := a.placeRound.Load(); q.Promise && a.databaseAwayForAll() {
		q.Round = &toldRound{Asked: time.Since(r.asked), Since: time.Since(r.since)}
	}
	raw, err := json.Marshal(q)
	if err != nil {
		return nil
	}
	sealed, err := a.cfg.Seal(placeQuestionSeal, raw)
	if err != nil {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, door+startup.PlacesPath, strings.NewReader(sealed))
	if err != nil {
		return nil
	}
	resp, err := way.RoundTrip(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, placeQuestionBody))
	if err != nil || resp.StatusCode != http.StatusOK {
		return nil
	}
	raw, err = a.cfg.Unseal(placeAnswerSeal, string(body))
	var answer placeAnswer
	if err != nil || json.Unmarshal(raw, &answer) != nil || answer.Once != q.Once {
		return nil
	}
	return &answer
}

// placeWay goes to the other servers directly, never through a proxy.
var placeWay = &http.Transport{MaxIdleConnsPerHost: 1, IdleConnTimeout: time.Minute}

// askShownPlaces is livetv.Options.AskPlaces.
func (a *App) askShownPlaces(ctx context.Context, node string, places []string) []string {
	ctx, cancel := context.WithTimeout(ctx, placeAskBriefly)
	defer cancel()
	nodes, err := a.cluster.AllNodes(ctx)
	if err != nil {
		return nil
	}
	for _, n := range nodes {
		if n.ID == node {
			answer, _ := a.askPlaceServer(ctx, n, placeQuestion{Places: places})
			return answer.Shown
		}
	}
	return nil
}

// askViewerRenewal is livetv.Options.AskRenewal. A database answer from any
// peer is authoritative. Without one, every peer from the last membership sample
// must promise not to take the lines.
func (a *App) askViewerRenewal(ctx context.Context, holders []string, span time.Duration) ([]string, time.Duration) {
	servers := a.placeServers.Load()
	if servers == nil || len(*servers) == 0 {
		return nil, 0
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	answers := make(chan placeAnswer, len(*servers))
	for _, n := range *servers {
		go func() {
			answer, _ := a.askPlaceServer(ctx, n, placeQuestion{Renew: true, Span: span, Places: holders})
			answers <- answer
		}()
	}
	unanimous := true
	for range *servers {
		answer := <-answers
		if answer.Checked {
			return answer.Shown, answer.Wrote
		}
		unanimous = unanimous && answer.Away
	}
	if unanimous {
		// A promise can preserve continuous reads, but cannot prove a
		// paused worker still holds a slot that may have changed hands.
		return holders, 0
	}
	return nil, 0
}

// notePlaceServers remembers who has to be asked: the servers that ran when the
// members were last read, and could take a place. During the time in which silence
// says nothing (refreshMembers) those of before stay with them.
func (a *App) notePlaceServers(nodes []cluster.Node, silenceCounts bool) {
	self := a.cluster.Self().ID
	var before []cluster.Node
	if p := a.placeServers.Load(); p != nil && !silenceCounts {
		before = *p
	}
	var servers []cluster.Node
	for _, n := range nodes {
		if n.ID == self || !n.ServerEligible() && !n.Caps.Roles.Has(config.RoleLiveTV) {
			continue
		}
		if n.Live || slices.ContainsFunc(before, func(b cluster.Node) bool { return b.ID == n.ID }) {
			servers = append(servers, n)
		}
	}
	a.placeServers.Store(&servers)
}

// shortRecordings is livetv.Options.ShortRecordings: a server that would claim a
// recording is there, and every one that might keeps it by the short lease.
func (a *App) shortRecordings() bool {
	servers := a.placeServers.Load()
	if servers == nil || !a.playStore().Enabled() {
		return false
	}
	able := false
	for _, n := range *servers {
		if !n.Caps.ShortRecordings && !n.Draining {
			return false
		}
		able = able || n.Caps.ShortRecordings && !n.Draining
	}
	return able
}

// askPlaces has the places of this server promised to it while nobody reaches the
// database. When another server does, or one doesn't answer, nothing is promised: this
// one's streams end when their places run out, and can be started on another.
// databaseElsewhere and databaseAwayForAll go by the answers.
func (a *App) askPlaces(ctx context.Context) {
	servers, db := a.placeServers.Load(), a.dbAvail.State()
	if servers == nil || len(*servers) == 0 || db.Reachable || a.liveTVAlone.Load() {
		return
	}
	places, asked := a.livetv.HeldPlaces(), time.Now()
	ctx, cancel := context.WithTimeout(ctx, placeAskWait)
	defer cancel()
	answers := make(chan placeAnswer, len(*servers))
	for _, n := range *servers {
		go func() {
			answer, heard := a.askPlaceServer(ctx, n, placeQuestion{Promise: true, Places: places})
			if heard && !answer.Away {
				a.databaseSeen.Store(&asked)
			}
			answers <- answer
		}()
	}
	since := db.DownSince
	for range *servers {
		answer := <-answers
		if !answer.Away {
			return
		}
		if from := asked.Add(-answer.AwayFor); from.After(since) {
			since = from
		}
	}
	a.livetv.PlacesPromised(asked, places)
	a.noteRound(&placeRound{asked: asked, since: since})
}

func (a *App) noteRound(next *placeRound) {
	for {
		last := a.placeRound.Load()
		if last != nil && !next.asked.After(last.asked) || a.placeRound.CompareAndSwap(last, next) {
			return
		}
	}
}

// runPlaceQuestions asks until ctx ends.
func (a *App) runPlaceQuestions(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var last time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if time.Since(last) >= placeAskEvery && a.dbAvail.Down() {
			last = time.Now()
			a.askPlaces(ctx)
		}
	}
}

// placesPromisedAt is when the places of this server were last promised, in the outage
// since down, or else down.
func (a *App) placesPromisedAt(down time.Time) time.Time {
	if r := a.placeRound.Load(); r != nil && r.asked.After(down) {
		return r.asked
	}
	return down
}

// sameOutage is how far apart two servers may notice that the database is gone.
const sameOutage = 10 * time.Second

// databaseElsewhere reports that another server said it reaches the database, late enough
// in this outage that it can't just not have noticed yet.
func (a *App) databaseElsewhere() bool {
	seen, db := a.databaseSeen.Load(), a.dbAvail.State()
	return seen != nil && !db.Reachable && seen.Sub(db.DownSince) >= sameOutage
}

// databaseAwayForAll reports that no server reached the database a short while ago,
// so that nobody can have changed what a viewer may see since this one lost it. What
// changes when one of them reaches it again counts here as late as it always does.
func (a *App) databaseAwayForAll() bool {
	r, db := a.placeRound.Load(), a.dbAvail.State()
	return r != nil && !db.Reachable && r.asked.After(db.DownSince) &&
		time.Since(r.asked) < livetv.LoginPlaceFor && r.since.Sub(db.DownSince) < sameOutage
}
