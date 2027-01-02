package app

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

type outageCluster struct {
	cluster.Cluster
	away  *bool
	other []cluster.Node
	nodes func() []cluster.Node // instead of other
}

func (*outageCluster) Mode() string { return cluster.ModePostgres }

func (c *outageCluster) AllNodes(context.Context) ([]cluster.Node, error) {
	if *c.away {
		return nil, errors.New("connection refused")
	}
	if c.nodes != nil {
		return c.nodes(), nil
	}
	return append([]cluster.Node{{ID: c.Self().ID, Live: true}}, c.other...), nil
}

// outageApp has the configuration and database of a, a cluster and a database monitor of
// the test's own, and no workers: those of a would read both while the test sets them.
// The Live TV services stay those of a, which the placer switches.
func outageApp(a *App, c *outageCluster, now func() time.Time) *App {
	c.Cluster = a.cluster
	return &App{cfg: a.cfg, db: a.db, log: a.log, deployment: a.deployment, livetv: a.livetv, onair: a.onair, cluster: c, dbAvail: store.NewAvailability(now)}
}

type outageLock struct{ held bool }

func (l *outageLock) Held(context.Context) bool { return l.held }
func (l *outageLock) Release()                  { l.held = false }

// What plays goes on while the database is away: on a server that is alone
// however long it takes, beside another one as long as its places at the
// providers are kept.
func TestLiveTVThroughADatabaseOutage(t *testing.T) {
	for _, tc := range []struct {
		name    string
		other   []cluster.Node
		slow    time.Duration // before the outage the list of nodes can't be read
		away    time.Duration
		unseen  bool // over before the monitor notices
		refused bool // another node has the lock afterwards
		plays   bool
	}{
		{name: "alone, ten seconds", away: 10 * time.Second, plays: true},
		{name: "alone, an hour", away: time.Hour, plays: true},
		{name: "alone, on a database that was slow before", slow: time.Minute, away: time.Hour, plays: true},
		{name: "alone, too short to be noticed", away: time.Second, unseen: true, plays: true},
		{name: "alone, the other node was silent before", other: []cluster.Node{{ID: "other"}}, away: 10 * time.Second, plays: true},
		{name: "alone, but another node has the place afterwards", away: 10 * time.Second, refused: true},
		{name: "one of two servers, ten seconds", other: []cluster.Node{{ID: "other", Live: true}}, away: 10 * time.Second, plays: true},
		{name: "one of two servers, until its places have run out", other: []cluster.Node{{ID: "other", Live: true}}, away: time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := setupTestApp(t, true)
			away, now := false, time.Unix(1_800_000_000, 0)
			a = outageApp(a, &outageCluster{away: &away, other: tc.other}, func() time.Time { return now })
			lock, refused := &outageLock{}, false
			p := newLiveTVPlacer(a)
			p.now = func() time.Time { return now }
			p.take = func(context.Context, bool) (liveTVPlaceLock, bool, error) {
				switch {
				case away:
					return nil, false, errors.New("connection refused")
				case refused:
					return nil, false, nil
				}
				lock = &outageLock{held: true}
				return lock, true, nil
			}
			t.Cleanup(p.release)
			p.step(t.Context())
			stream, done, err := a.admitLiveTVWork(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			done = sync.OnceFunc(done)
			defer done()
			context.AfterFunc(stream, done)

			for away = tc.slow > 0; tc.slow > 0; tc.slow -= 10 * time.Second {
				now = now.Add(10 * time.Second)
				p.step(t.Context())
			}
			away, lock.held = true, false // the lock ends with its session
			for range 10 {
				now = now.Add(tc.away / 10)
				if !tc.unseen {
					a.dbAvail.Fail(errors.New("connection refused"))
				}
				p.step(t.Context())
			}
			away, refused = false, tc.refused
			a.dbAvail.OK()
			p.step(t.Context())
			if plays := stream.Err() == nil; plays != tc.plays {
				t.Errorf("the stream plays: %v, want %v", plays, tc.plays)
			}
			if lock.held == tc.refused || a.liveTVWorkAllowed() == tc.refused {
				t.Errorf("afterwards: lock held %v, new streams allowed %v", lock.held, a.liveTVWorkAllowed())
			}
		})
	}
}

// After an outage every other server looks dead until it has written its row
// again. That says nothing about it for as long as a server may be silent.
func TestAnotherServersSilenceAfterAnOutage(t *testing.T) {
	const second = time.Second
	for _, tc := range []struct {
		name      string
		dedicated bool          // the other one is the dedicated Live TV server
		gone      time.Duration // when it died, 0: it lives
		outages   []time.Duration
		back      time.Duration // how long it needs to write its row after an outage
		watch     time.Duration // after the last outage
		// What this full server decides: when it stands in, or is alone, after the
		// last outage began. Never is -1, from the start 0.
		standIn, alone time.Duration
	}{
		{name: "the dedicated one writes a little later", dedicated: true, outages: []time.Duration{25 * second}, back: 6 * second, watch: 60 * second, standIn: -1, alone: -1},
		{name: "the dedicated one died in the outage", dedicated: true, gone: 110 * second, outages: []time.Duration{25 * second}, watch: 60 * second, standIn: 45 * second, alone: 45 * second},
		{name: "the dedicated one was gone before", dedicated: true, gone: second, outages: []time.Duration{25 * second}, watch: 60 * second},
		{name: "another full one writes a little later", outages: []time.Duration{25 * second}, back: 6 * second, watch: 60 * second, standIn: -1, alone: -1},
		{name: "one second between two outages", outages: []time.Duration{25 * second, 60 * second}, back: 6 * second, watch: second, standIn: -1, alone: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := setupTestApp(t, true)
			away, start := false, time.Unix(1_800_000_000, 0)
			now := start
			self := a.cluster.Self().ID
			if tc.dedicated {
				if err := a.cfg.Update(func(c *config.Config) error { c.LiveTV.NodeID, c.LiveTV.ServerNodes = "other", false; return nil }); err != nil {
					t.Fatal(err)
				}
			}
			written := now
			a = outageApp(a, &outageCluster{away: &away, nodes: func() []cluster.Node {
				other := cluster.Node{ID: "other", Live: now.Sub(written) < clusterLiveAfter, ProtocolVersion: 1, InternalAddress: "https://127.0.0.1", Caps: cluster.Caps{LiveTVPlacement: true}}
				if tc.dedicated {
					other.Caps.Roles = config.NodeRoles{config.RoleLiveTV}
				}
				return []cluster.Node{{ID: self, Live: true, ProtocolVersion: 1, Caps: cluster.Caps{LiveTVPlacement: true}}, other}
			}}, func() time.Time { return now })
			p := newLiveTVPlacer(a)
			p.now = func() time.Time { return now }
			p.take = func(context.Context, bool) (liveTVPlaceLock, bool, error) {
				if away {
					return nil, false, errors.New("connection refused")
				}
				return &outageLock{held: true}, true, nil
			}
			t.Cleanup(p.release)
			var from time.Time
			standIn, alone := time.Duration(-1), time.Duration(-1)
			run := func(d time.Duration) {
				for range d / second {
					if silent := now.Sub(from) < tc.back; !away && !silent && (tc.gone == 0 || now.Sub(start) < tc.gone) {
						written = now
					}
					if away {
						a.dbAvail.Fail(errors.New("connection refused"))
					} else {
						a.dbAvail.OK()
					}
					p.step(t.Context())
					if !from.IsZero() {
						if a.liveTVStandIn.Load() && standIn < 0 {
							standIn = now.Sub(from)
						}
						if a.liveTVAlone.Load() && alone < 0 {
							alone = now.Sub(from)
						}
					}
					now = now.Add(second)
				}
			}
			run(100 * second)
			for i, d := range tc.outages {
				if i > 0 {
					away, from = false, now
					run(second)
				}
				away, from, standIn, alone = true, now, -1, -1
				run(d)
			}
			served := a.liveTVWorker.Load()
			away = false
			// From here on from is the end of the outage for the other's row, and the
			// moments are told from its beginning.
			began := from
			from = now
			offset := from.Sub(began)
			if standIn > 0 || alone > 0 {
				t.Fatalf("decided during the outage: stand-in %v, alone %v", standIn, alone)
			}
			run(tc.watch)
			told := func(d time.Duration) time.Duration {
				if d > 0 {
					return d + offset
				}
				return d
			}
			if got := told(standIn); got != tc.standIn {
				t.Errorf("stands in after %v, want %v", got, tc.standIn)
			}
			if got := told(alone); got != tc.alone {
				t.Errorf("alone after %v, want %v", got, tc.alone)
			}
			if tc.name == "one second between two outages" && served {
				t.Error("beside another server it went on for a minute without the database")
			}
		})
	}
}

type pairLock struct{ holder, self *string }

func (l pairLock) Held(context.Context) bool { return *l.holder == *l.self }
func (l pairLock) Release() {
	if l.Held(context.Background()) {
		*l.holder = ""
	}
}

// A dedicated Live TV server and a full one lose the database together. When it
// is back neither has written its row yet, whichever looks first: the channel
// plays on where it was.
func TestAPairAfterASharedOutage(t *testing.T) {
	for _, first := range []string{"full", "dedicated"} {
		t.Run("the "+first+" server looks first", func(t *testing.T) {
			server, worker := newLiveTVPair(t)
			sid, wid := server.cluster.Self().ID, worker.cluster.Self().ID
			if err := server.cfg.Update(func(c *config.Config) error { c.LiveTV.NodeID, c.LiveTV.ServerNodes = wid, false; return nil }); err != nil {
				t.Fatal(err)
			}
			if err := worker.cfg.RefreshShared(t.Context()); err != nil {
				t.Fatal(err)
			}
			away, now := false, time.Unix(1_800_000_000, 0)
			seen := map[string]time.Time{sid: now, wid: now}
			nodes := func() []cluster.Node {
				live := func(id string) bool { return now.Sub(seen[id]) < clusterLiveAfter }
				return []cluster.Node{
					{ID: sid, Live: live(sid), ProtocolVersion: 1, Caps: cluster.Caps{LiveTVPlacement: true}},
					{ID: wid, Live: live(wid), ProtocolVersion: 1, InternalAddress: "https://127.0.0.1", Caps: cluster.Caps{LiveTVPlacement: true, Roles: config.NodeRoles{config.RoleLiveTV}}},
				}
			}
			clock := func() time.Time { return now }
			server = outageApp(server, &outageCluster{away: &away, nodes: nodes}, clock)
			worker = outageApp(worker, &outageCluster{away: &away, nodes: nodes}, clock)
			holder := ""
			placer := func(a *App, id string) *liveTVPlacer {
				p := newLiveTVPlacer(a)
				p.now = func() time.Time { return now }
				p.take = func(context.Context, bool) (liveTVPlaceLock, bool, error) {
					if away {
						return nil, false, errors.New("connection refused")
					}
					if holder != "" && holder != id {
						return nil, false, nil
					}
					holder = id
					return pairLock{&holder, &id}, true, nil
				}
				t.Cleanup(p.release)
				return p
			}
			full, dedicated := placer(server, sid), placer(worker, wid)
			step := func() {
				for _, a := range []*App{server, worker} {
					if away {
						a.dbAvail.Fail(errors.New("connection refused"))
					} else {
						a.dbAvail.OK()
					}
				}
				if first == "full" {
					full.step(t.Context())
					dedicated.step(t.Context())
				} else {
					dedicated.step(t.Context())
					full.step(t.Context())
				}
				now = now.Add(time.Second)
			}
			dedicated.step(t.Context())
			step()
			stream, done, err := worker.admitLiveTVWork(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			done = sync.OnceFunc(done)
			defer done()
			context.AfterFunc(stream, done)
			away, holder = true, "" // the sessions end with the database
			for range 25 {
				step()
			}
			away = false
			for i := range 60 {
				step()
				if i >= 5 {
					seen[sid], seen[wid] = now, now
				}
				if holder == sid {
					t.Fatalf("%d s after the outage the full server has Live TV", i)
				}
			}
			if stream.Err() != nil || holder != wid {
				t.Fatalf("the channel ended after the outage: %v, Live TV is at %q", stream.Err(), holder)
			}
		})
	}
}
