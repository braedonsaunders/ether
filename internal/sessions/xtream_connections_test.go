package sessions

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

// A lease tells what an Xtream login plays. It refuses nothing, also past the login's own
// limit.
func TestAnXtreamLeaseOnlyCounts(t *testing.T) {
	db := store.OpenTest(t)
	ctx := context.Background()
	now := time.Now()
	if _, err := db.ExecContext(ctx, `INSERT INTO auth_users(id,username,title,active,created_at,updated_at,stream_limit) VALUES(1,'viewer','Viewer',1,0,0,3)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO identity_grants(hash,viewer_id,surface,device_id,client,product,version,created,last_used,expires,xtream_stream_limit) VALUES('grant',1,'xtream','tv','','','',0,0,?,2)`, now.Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	b := &Broker{deps: BrokerDeps{DB: db, SurfacePolicy: testSessionPolicy, Now: func() time.Time { return now }}, sessions: map[string]*brokerSession{}}
	s := &lazyStreams{db: db, broker: b, protocol: "xtream", grants: xtreamGrants{}}
	r := httptest.NewRequest("GET", "http://ether.test/file", nil)
	r.RemoteAddr = "192.0.2.1:1234"
	film := func(item int64) frontend.PlanRequest {
		return frontend.PlanRequest{Protocol: "xtream", Viewer: &core.Viewer{ID: 1}, Item: core.MovieKey(item), Device: core.Device{ID: "tv"}}
	}
	active := func(what string, want int) {
		t.Helper()
		if n, err := s.AppConnections(ctx, "password"); err != nil || n != want {
			t.Fatalf("%s: %d active, %v, want %d", what, n, err, want)
		}
	}
	for item := range int64(3) {
		_, release, err := s.RenewAppConnection(r, "password", film(item+1))
		if err != nil {
			t.Fatal(item, err)
		}
		release()
	}
	active("three at a limit of two", 3)
	if limit, err := s.AppConnectionLimit(ctx, "password"); err != nil || limit != 2 {
		t.Fatal("effective limit", limit, err)
	}

	now = now.Add(xtreamConnectionTTL + time.Second)
	active("nobody asked any more", 0)
	if _, err := db.ExecContext(ctx, `UPDATE identity_grants SET revoked=1`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.RenewAppConnection(r, "password", film(2)); err == nil {
		t.Fatal("a login that was taken back still plays")
	}
}

type xtreamGrants struct{}

func (xtreamGrants) GrantReference(context.Context, string, string) (string, *core.Viewer, error) {
	return "grant", &core.Viewer{ID: 1}, nil
}
func (xtreamGrants) ValidateGrantReference(context.Context, string, string, int64) error { return nil }

// One viewer's sign-in waits for the database. The stream of another one is noted meanwhile.
func TestASlowDatabaseHoldsUpNoOtherLease(t *testing.T) {
	db := store.OpenTest(t)
	db.SetMaxOpenConns(1)
	taken, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	apply := make(chan struct{})
	writes := store.NewOutbox(store.OutboxOptions[xtreamLeaseKey, xtreamLeaseWrite]{Name: "leases", Cap: 8,
		Apply: func(context.Context, xtreamLeaseKey, xtreamLeaseWrite) error { <-apply; return nil }})
	defer writes.Close(context.Background())
	defer close(apply)
	b := &Broker{deps: BrokerDeps{DB: db, SurfacePolicy: testSessionPolicy, Now: time.Now}, sessions: map[string]*brokerSession{}, xtreamWrites: writes}
	s := &lazyStreams{db: db, broker: b, protocol: "xtream", grants: xtreamGrants{}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	waits := db.Stats().WaitCount
	go s.AppConnections(ctx, "password")
	for db.Stats().WaitCount == waits {
		time.Sleep(time.Millisecond)
	}
	noted := make(chan struct{})
	go func() {
		defer close(noted)
		_, _ = b.writeXtreamLease(ctx, db, xtreamLeaseWrite{xtreamLeaseKey: xtreamLeaseKey{"other", "film"}, viewer: 2})
	}()
	select {
	case <-noted:
	case <-time.After(mustCome):
		t.Error("it waits for the database of somebody else")
	}
}

// filmHost notes the name under which a film is counted while it opens.
type filmHost struct {
	lazyChannelBackend
	client string
}

func (f *filmHost) OpenFilm(ctx context.Context, _ *core.Viewer, caps core.ClientCaps, open func(context.Context) error) error {
	f.client = caps.ClientID
	return open(ctx)
}

// Live TV finds the film that is being opened among the playbacks: it must not take it for
// another one of the same viewer.
func TestAFilmIsKnownByItsNameWhileItOpens(t *testing.T) {
	world := newLinkWorld(t, "xtream")
	films := &filmHost{}
	films.allowed.Store(true)
	world.servers[0].broker.deps.Live = films
	world.servers[0].want("a film", world.link(t, "film", 0), 200)
	world.servers[0].broker.mu.Lock()
	defer world.servers[0].broker.mu.Unlock()
	for _, playing := range world.servers[0].broker.sessions {
		if playing.clientID != films.client {
			t.Errorf("it plays as %q and opened as %q", playing.clientID, films.client)
		}
	}
	if films.client == "" {
		t.Error("Live TV was not asked")
	}
}

// counted is the row of the only place that is asked for, and whether it counts as playing.
func (s *linkServer) counted(now time.Time) (number int64, plays bool) {
	s.t.Helper()
	var rows int
	var expires int64
	if err := s.lazy.db.QueryRow(`SELECT COUNT(*),MAX(created),MAX(expires) FROM sessions_xtream_connections`).Scan(&rows, &number, &expires); err != nil || rows != 1 {
		s.t.Fatal(rows, err)
	}
	return number, expires > now.UnixMilli()
}

// opened is the only stream of a server.
func (s *linkServer) opened() *brokerSession {
	s.t.Helper()
	s.broker.mu.Lock()
	defer s.broker.mu.Unlock()
	if len(s.broker.sessions) != 1 {
		s.t.Fatalf("%d streams", len(s.broker.sessions))
	}
	for _, one := range s.broker.sessions {
		return one
	}
	return nil
}

func (l *xtreamLease) isOver() bool { l.mu.Lock(); defer l.mu.Unlock(); return l.over }

type slowLive struct {
	*lazyChannelBackend
	begun, goOn chan struct{}
}

func (l slowLive) Tune(ctx context.Context, u *core.Viewer, channel string, caps core.ClientCaps, session string) (string, error) {
	close(l.begun)
	<-l.goOn
	return l.lazyChannelBackend.Tune(ctx, u, channel, caps, session)
}

// Two servers with one database. The first counts a channel and opens it slowly, the second
// counts and opens the same one meanwhile. The end of the first takes back only its own.
func TestALateEndLeavesTheOtherServersStream(t *testing.T) {
	world := newLinkWorld(t, "xtream")
	first, second := world.servers[0], world.servers[1]
	slow := slowLive{first.live, make(chan struct{}), make(chan struct{})}
	first.broker.deps.Live = slow
	link := world.link(t, "channel", 0)
	var opens sync.WaitGroup
	opens.Go(func() { first.want("the first", link, http.StatusOK) })
	<-slow.begun
	one, plays := first.counted(world.now)
	if !plays {
		t.Error("the first doesn't count while it opens")
	}
	second.want("the second", link, http.StatusOK)
	two, _ := second.counted(world.now)
	if two <= one {
		t.Errorf("number %d after %d", two, one)
	}
	close(slow.goOn)
	opens.Wait()
	first.want("the first again", link, http.StatusOK) // it renews nothing of the second
	lease := first.opened().xtreamLease
	first.forget()
	for !lease.isOver() {
		time.Sleep(time.Millisecond)
	}
	if number, plays := second.counted(world.now); number != two || !plays {
		t.Errorf("after the end of the first the row has number %d, not %d, and counts: %t", number, two, plays)
	}
	lease = second.opened().xtreamLease
	second.forget()
	for !lease.isOver() {
		time.Sleep(time.Millisecond)
	}
	if _, plays := second.counted(world.now); plays {
		t.Error("it still counts after both ended")
	}
	world.now = world.now.Add(-time.Minute) // a server whose clock is behind
	second.want("once more", link, http.StatusOK)
	if number, plays := second.counted(world.now); number <= two || !plays {
		t.Errorf("number %d after %d, counts: %t", number, two, plays)
	}
}

// The first of two servers goes on after the second has ended. It counts again.
func TestAStreamCountsAgainOnceTheOtherIsOver(t *testing.T) {
	world := newLinkWorld(t, "xtream")
	first, second := world.servers[0], world.servers[1]
	link := world.link(t, "channel", 0)
	first.want("the first", link, http.StatusOK)
	second.want("the second", link, http.StatusOK)
	lease := second.opened().xtreamLease
	second.forget()
	for !lease.isOver() {
		time.Sleep(time.Millisecond)
	}
	first.want("the first goes on", link, http.StatusOK)
	if _, plays := first.counted(world.now); !plays {
		t.Error("the first plays and doesn't count")
	}
}

// One server numbers its streams itself, and writes them later.
func TestOneServerEndsOnlyItsOwnStream(t *testing.T) {
	db := store.OpenTest(t)
	if _, err := db.Exec(`INSERT INTO auth_users(id,username,title,active,created_at,updated_at) VALUES(1,'viewer','Viewer',1,0,0)`); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, late := range []bool{false, true} { // each start is written before the next step
		writes := store.NewOutbox(store.OutboxOptions[xtreamLeaseKey, xtreamLeaseWrite]{Name: "leases", Cap: 8,
			Apply: func(ctx context.Context, _ xtreamLeaseKey, row xtreamLeaseWrite) error {
				return saveXtreamLease(ctx, db, row)
			}})
		b := &Broker{deps: BrokerDeps{DB: db, Now: func() time.Time { return now }}, xtreamWrites: writes}
		key := xtreamLeaseKey{"grant", map[bool]string{false: "at once", true: "late"}[late]}
		start := func() *xtreamLease {
			l := &xtreamLease{b: b, db: db, row: xtreamLeaseWrite{xtreamLeaseKey: key, viewer: 1}}
			if err := l.renew(t.Context()); err != nil {
				t.Fatal(err)
			}
			for waits := late; waits; time.Sleep(time.Millisecond) {
				_, waits = writes.Pending(key)
			}
			return l
		}
		one := start()
		two := start()
		if two.row.number <= one.row.number {
			t.Errorf("number %d after %d", two.row.number, one.row.number)
		}
		_ = one.renew(t.Context())
		one.end()
		if err := writes.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
		var number, expires int64
		if err := db.QueryRow(`SELECT created,expires FROM sessions_xtream_connections WHERE target=?`, key.target).Scan(&number, &expires); err != nil || number != two.row.number || expires <= now.UnixMilli() {
			t.Errorf("late=%t: number %d, not %d, counts: %t, %v", late, number, two.row.number, expires > now.UnixMilli(), err)
		}
	}
}

// A television plays on one server. Another one counts the same place, or another channel of
// that device, and dies before anything opens. The television is not left while it reads.
func TestAStreamIsNotLeftBecauseAnotherServerDied(t *testing.T) {
	world := newLinkWorld(t, "xtream")
	first, second := world.servers[0], world.servers[1]
	pressed := &Broker{deps: BrokerDeps{DB: first.lazy.db, Now: func() time.Time { return world.now }}, cluster: &brokerCluster{}}
	play := func(on *linkServer, channel string) *xtreamLease {
		t.Helper()
		l, err := on.lazy.startXtream(t.Context(), httptest.NewRequest(http.MethodGet, "/", nil), "grant-reference", 1, "", frontend.PlanRequest{Channel: channel, Device: core.Device{ID: "app-tv"}})
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	left := func() bool {
		return slices.ContainsFunc(pressed.LeftAway(t.Context(), 1, core.ClientCaps{Protocol: "xtream", App: "app", ClientID: "app-phone", ClientIP: "192.0.2.1"}),
			func(l core.FilmLeaver) bool { return l.ID == "app-tv" && l.LeftIn <= 0 })
	}
	for _, other := range []string{"channel", "another"} {
		reads := play(first, "channel")
		play(second, other)
		for second := 1; second <= 60; second++ {
			world.now = world.now.Add(time.Second)
			if second%int(xtreamConnectionHeartbeat/time.Second) == 0 {
				if err := reads.renew(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			if left() {
				t.Errorf("%s: left after %d s, and it reads", other, second)
				break
			}
		}
		world.now = world.now.Add(awayLeft + time.Second)
		if !left() {
			t.Errorf("%s: it asks for nothing any more and isn't left", other)
		}
		world.now = world.now.Add(time.Minute)
	}
}

// The first of two streams on one server goes on after the second has ended. It counts again,
// also before that is written.
func TestOneServerCountsTheStreamThatGoesOn(t *testing.T) {
	world := newLinkWorld(t, "xtream")
	s := world.servers[0].lazy
	for _, late := range []bool{false, true} { // the end of the second is written before the first asks again
		var writing sync.Mutex
		writes := store.NewOutbox(store.OutboxOptions[xtreamLeaseKey, xtreamLeaseWrite]{Name: "leases", Cap: 8,
			Apply: func(ctx context.Context, _ xtreamLeaseKey, row xtreamLeaseWrite) error {
				writing.Lock()
				defer writing.Unlock()
				return saveXtreamLease(ctx, s.db, row)
			}})
		s.broker = &Broker{deps: BrokerDeps{DB: s.db, Now: func() time.Time { return world.now }}, xtreamWrites: writes}
		key := xtreamLeaseKey{"grant-reference", map[bool]string{false: "at once", true: "late"}[late]}
		written := func() {
			for waits := true; waits; time.Sleep(time.Millisecond) {
				_, waits = writes.Pending(key)
			}
		}
		renew := func(l *xtreamLease) {
			if err := l.renew(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		one := &xtreamLease{b: s.broker, db: s.db, row: xtreamLeaseWrite{xtreamLeaseKey: key, viewer: 1}}
		two := &xtreamLease{b: s.broker, db: s.db, row: one.row}
		renew(one)
		renew(two)
		written()
		if !late {
			writing.Lock()
		}
		two.end()
		if late {
			written()
			writing.Lock()
		}
		renew(one)
		rows, err := s.localXtreamLeases(t.Context(), 1, world.now.UnixMilli())
		if err != nil || rows[key].expires <= world.now.UnixMilli() {
			t.Errorf("late=%t: it plays and doesn't count: %v", late, err)
		}
		writing.Unlock()
		if err := writes.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
		var expires int64
		if err := s.db.QueryRow(`SELECT expires FROM sessions_xtream_connections WHERE target=?`, key.target).Scan(&expires); err != nil || expires <= world.now.UnixMilli() {
			t.Errorf("late=%t: it plays and isn't stored so: %v", late, err)
		}
	}
}

// An app asks for its channel again and again, each time with a new link, and several at once.
// They read one stream. Another channel of the viewer and one of somebody else still start.
func TestFreshLinksToARunningChannelFillNothing(t *testing.T) {
	world := newLinkWorld(t, "xtream")
	s := world.servers[0]
	links := make([]string, 0, 1500)
	for range cap(links) {
		links = append(links, world.link(t, "channel", 0))
	}
	var together sync.WaitGroup
	for _, link := range links[:8] {
		together.Go(func() { s.want("together", link, http.StatusOK) })
	}
	together.Wait()
	for _, link := range links[8:] {
		s.want("again", link, http.StatusOK)
	}
	s.broker.mu.Lock()
	entries, streams := len(s.broker.lazySessions), len(s.broker.sessions)
	s.broker.mu.Unlock()
	if tunes := s.live.tunes.Load(); entries != 1 || streams != 1 || tunes != 1 || s.live.stops.Load() != 0 {
		t.Errorf("%d entries, %d streams, %d openings, %d ends", entries, streams, tunes, s.live.stops.Load())
	}
	if _, err := s.lazy.db.Exec(`INSERT INTO auth_users(id,username,title,active,created_at,updated_at) VALUES(2,'other','Other',1,0,0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.lazy.db.Exec(`INSERT INTO identity_grants(hash,viewer_id,surface,device_id,client,product,version,created,last_used,expires) VALUES('grant-reference-2',2,'xtream','device','','','',0,0,?)`, world.now.Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	for _, viewer := range []int64{1, 2} {
		world.grants.viewer.Store(viewer)
		path, err := s.lazy.Issue(t.Context(), "credential", frontend.PlanRequest{Viewer: &core.Viewer{ID: viewer}, Device: core.Device{ID: "another"}, Protocol: "xtream", Channel: "channel"})
		if err != nil {
			t.Fatal(viewer, err)
		}
		s.want("another channel", path, http.StatusOK)
	}
}
