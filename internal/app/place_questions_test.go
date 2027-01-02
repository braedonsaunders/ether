package app

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/nodewire"
	"github.com/braedonsaunders/ether/internal/startup"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestServersAskEachOtherForPlaces(t *testing.T) {
	asked, asking := newLiveTVPair(t)
	asked.dbAvail, asking.dbAvail = store.NewAvailability(nil), store.NewAvailability(nil)
	var passed []string // the bodies of what isn't a question
	outage := startup.NewDatabaseOutage()
	outage.SetMedia(func(_ http.Handler, w http.ResponseWriter, r *http.Request) bool { return asked.answerPlaces(w, r) })
	gate := &startup.Gate{Tracker: startup.NewTracker("", nil), DatabaseOutage: func() *startup.DatabaseOutage { return outage }}
	gate.Open(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		passed = append(passed, string(body))
		http.NotFound(w, r)
	}))
	door := httptest.NewServer(gate)
	defer door.Close()
	self, other := asking.cluster.Self().ID, asked.cluster.Self().ID
	node := cluster.Node{ID: other, Live: true, Addrs: []string{door.URL}}

	t.Run("only a question of the cluster is answered, and once", func(t *testing.T) {
		good := placeQuestion{From: self, To: other, Once: "first", At: time.Now().UnixMilli(), Promise: true}
		seal := func(change func(*placeQuestion)) string {
			t.Helper()
			q := good
			change(&q)
			raw, err := json.Marshal(q)
			if err != nil {
				t.Fatal(err)
			}
			sealed, err := asking.cfg.Seal(placeQuestionSeal, raw)
			if err != nil {
				t.Fatal(err)
			}
			return sealed
		}
		first := seal(func(*placeQuestion) {})
		answer, err := asking.cfg.Seal(placeAnswerSeal, []byte(`{"Once":"x"}`))
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name, body string
			want       int
		}{
			{"a question", first, http.StatusOK},
			{"the same once more", first, http.StatusNotFound},
			{"for another server", seal(func(q *placeQuestion) { q.Once, q.To = "2", "third" }), http.StatusNotFound},
			{"from itself", seal(func(q *placeQuestion) { q.Once, q.From = "3", other }), http.StatusNotFound},
			{"an old one", seal(func(q *placeQuestion) { q.Once, q.At = "4", time.Now().Add(-time.Hour).UnixMilli() }), http.StatusNotFound},
			{"without a number", seal(func(q *placeQuestion) { q.Once = "" }), http.StatusNotFound},
			{"an answer sent back", answer, http.StatusNotFound},
			{"not sealed", `{"Promise":true}`, http.StatusNotFound},
			{"too large", strings.Repeat("x", placeQuestionBody+1), http.StatusNotFound},
		} {
			passed = nil
			resp, err := http.Post(door.URL+startup.PlacesPath, "", strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Errorf("%s: %d, want %d", tc.name, resp.StatusCode, tc.want)
			}
			if tc.want == http.StatusNotFound && (len(passed) != 1 || passed[0] != tc.body) {
				t.Errorf("%s: the next handler didn't get the request as it was", tc.name)
			}
		}
	})

	servers := []cluster.Node{node}
	asking.placeServers.Store(&servers)
	asking.liveTVWorker.Store(true)
	asking.liveTVAlone.Store(false)
	t.Run("a healthy peer renews only this workers current claims", func(t *testing.T) {
		ctx := t.Context()
		holder := self + ".live"
		_, err := asked.db.ExecContext(ctx, "INSERT INTO livetv_login_slots(source_id,login_id,slot,holder,until_ms) VALUES('live','account',0,?,1),('live','account',1,?,1)", holder, other+".new")
		if err != nil {
			t.Fatal(err)
		}
		held, wrote := asking.askViewerRenewal(ctx, []string{holder, self + ".old", other + ".new"}, livetv.LoginPlaceFor)
		if wrote != livetv.LoginPlaceFor || len(held) != 1 || held[0] != holder {
			t.Fatalf("wrote %v, got %v", wrote, held)
		}
		var until int64
		if err := asked.db.QueryRowContext(ctx, "SELECT until_ms FROM livetv_login_slots WHERE holder=?", holder).Scan(&until); err != nil || until <= time.Now().UnixMilli() {
			t.Fatalf("peer did not extend the claim: %d %v", until, err)
		}
	})
	gone := errors.New("gone")
	down := func() time.Time { return asking.dbAvail.State().DownSince }
	round := func() (promised, forAll bool) {
		asking.placeRound.Store(nil)
		asking.askPlaces(t.Context())
		return asking.placesPromisedAt(down()).After(down()), asking.databaseAwayForAll()
	}
	asking.dbAvail.Fail(gone)

	t.Run("the other one reaches the database", func(t *testing.T) {
		if promised, forAll := round(); promised || forAll {
			t.Errorf("promised %v, away for all %v", promised, forAll)
		}
	})
	t.Run("nobody reaches it", func(t *testing.T) {
		asked.dbAvail.Fail(gone)
		defer asked.dbAvail.OK()
		outage.SetReachable(false)
		defer outage.SetReachable(true)
		if promised, forAll := round(); !promised || !forAll {
			t.Errorf("promised %v, away for all %v", promised, forAll)
		}
	})
	t.Run("one of two doesn't answer", func(t *testing.T) {
		asked.dbAvail.Fail(gone)
		defer asked.dbAvail.OK()
		three := append(servers, cluster.Node{ID: "third", Live: true, Addrs: []string{"http://127.0.0.1:1"}})
		asking.placeServers.Store(&three)
		defer asking.placeServers.Store(&servers)
		if promised, forAll := round(); promised || forAll {
			t.Errorf("promised %v, away for all %v", promised, forAll)
		}
	})
	if asking.placesPromisedAt(down()).Add(livetv.LoginPlaceFor).Before(time.Now()) {
		t.Error("a round just asked counts for no time")
	}
}

// A server that only shows Live TV has no address for the outside. It is asked over the
// private line, where the membership can't be read from the database either.
func TestAPrivateServerIsAskedForItsPlaces(t *testing.T) {
	ctx := t.Context()
	asking, asked := newLiveTVPair(t)
	away := make(chan struct{})
	for _, a := range []*App{asking, asked} {
		a.dbAvail, a.cluster = store.NewAvailability(nil), &unreadCluster{Cluster: a.cluster, away: away}
	}
	stop, err := asked.startPrivateRuntime(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	self := asking.cluster.Self()
	id := nodewire.Identity{Cluster: asking.cfg.Get().Server.MachineIdentifier, NodeID: self.ID, Boot: self.Incarnation}
	snapshot, err := issueAutoPrivateSnapshot(ctx, asking.db, asking.cfg, id, []string{"127.0.0.1"}, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	guard, err := nodewire.NewGuard(snapshot, func(ctx context.Context, id nodewire.Identity, _ *x509.Certificate) error {
		_, err := asking.privateMember(ctx, id)
		return err
	}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	asking.deployment = &deploymentRuntime{guard: guard}

	other := asked.cluster.Self()
	other.InternalAddress, other.Live, self.Live = asked.deployment.getBoundInternalAddr(), true, true
	other.Caps.Roles = config.NodeRoles{config.RoleLiveTV}
	if len(other.Addrs) != 0 || other.InternalAddress == "" {
		t.Fatalf("not a server without an address: %v, inside %q", other.Addrs, other.InternalAddress)
	}
	for _, a := range []*App{asking, asked} {
		a.noteMembers([]cluster.Node{self, other}, time.Now(), true)
		a.dbAvail.Fail(errors.New("gone"))
	}
	asking.notePlaceServers([]cluster.Node{self, other}, true)
	asking.liveTVWorker.Store(true)
	close(away)
	stays := func(want bool, when string) {
		t.Helper()
		if ready, _ := asking.readyCheck(ctx); ready != want {
			t.Errorf("%s: ready for a balancer %v, want %v", when, ready, want)
		}
	}
	stays(true, "nobody was asked yet")
	asking.askPlaces(ctx)
	stays(true, "no server reaches the database")
	if !asking.databaseAwayForAll() {
		t.Error("the other server was not asked, or not heard")
	}
	asked.dbAvail.OK()
	asking.askPlaces(ctx)
	stays(true, "the other one may not have noticed yet")
	now := time.Now()
	asking.dbAvail = store.NewAvailability(func() time.Time { return now.Add(-sameOutage) })
	asking.dbAvail.Fail(errors.New("gone"))
	stays(true, "a new outage, nobody was asked in it yet")
	asking.askPlaces(ctx)
	stays(false, "the other one still reaches the database")
}

// unreadCluster can't read the members once away is closed.
type unreadCluster struct {
	cluster.Cluster
	away chan struct{}
}

func (c *unreadCluster) AllNodes(ctx context.Context) ([]cluster.Node, error) {
	select {
	case <-c.away:
		return nil, errors.New("connection refused")
	default:
		return c.Cluster.AllNodes(ctx)
	}
}

func (c *unreadCluster) Nodes(ctx context.Context) ([]cluster.Node, error) { return c.AllNodes(ctx) }

// Right after an outage every other server looks silent. They are asked all the same
// if it comes again.
func TestPlaceServersOutliveTheSilenceAfterAnOutage(t *testing.T) {
	a, _ := newLiveTVPair(t)
	names := func() (out []string) {
		for _, n := range *a.placeServers.Load() {
			out = append(out, n.ID)
		}
		return out
	}
	nodes := []cluster.Node{{ID: a.cluster.Self().ID, Live: true}, {ID: "second", Live: true}, {ID: "off"}}
	a.notePlaceServers(nodes, true)
	if got := names(); len(got) != 1 || got[0] != "second" {
		t.Fatalf("asks %v", got)
	}
	nodes[1].Live = false
	a.notePlaceServers(nodes, false)
	if got := names(); len(got) != 1 || got[0] != "second" {
		t.Errorf("right after an outage: asks %v", got)
	}
	a.notePlaceServers(nodes, true)
	if got := names(); len(got) != 0 {
		t.Errorf("once silence counts: asks %v", got)
	}
}
