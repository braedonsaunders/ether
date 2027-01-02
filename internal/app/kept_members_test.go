package app

import (
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/nodewire"
)

// While the database is away, a running channel goes on between the servers that were
// members when it went, for as long as a viewer's permission does. Nothing else does.
func TestRunningLiveTVKnowsTheOtherServersInAnOutage(t *testing.T) {
	away := true
	a := outageApp(setupTestAppConfigured(t, true, Options{}, nil), &outageCluster{away: &away}, nil)
	a.dbAvail.Fail(errors.New("gone"))
	down := a.dbAvail.State().DownSince
	other := cluster.Node{ID: "other", Incarnation: "boot", Live: true, Caps: cluster.Caps{Roles: config.NodeRoles{config.RoleLiveTV}}}
	id := nodewire.Identity{Cluster: a.cfg.Get().Server.MachineIdentifier, NodeID: other.ID, Boot: other.Incarnation}
	restarted := id
	restarted.Boot = "next boot"

	recently, longAgo := time.Now(), time.Now().Add(-2*livetv.LoginPlaceFor)
	for _, tc := range []struct {
		name    string
		running bool
		read    time.Time
		forAll  bool
		id      nodewire.Identity
		want    bool
	}{
		{"a piece", true, recently, false, id, true},
		{"anything else", false, recently, true, id, false},
		{"a piece, too long after the last look", true, longAgo, false, id, false},
		{"a piece, away for all", true, longAgo, true, id, true},
		{"a server that has started again", true, recently, true, restarted, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a.noteMembers([]cluster.Node{other}, tc.read, true)
			a.placeRound.Store(nil)
			if tc.forAll {
				a.placeRound.Store(&placeRound{asked: down.Add(time.Millisecond), since: down}) // some clocks tick slowly
			}
			ctx := t.Context()
			if tc.running {
				ctx = forRunningLiveTV(ctx)
			}
			if n, err := a.privateMember(ctx, tc.id); (err == nil) != tc.want || tc.want && n.ID != other.ID {
				t.Fatalf("member %q, %v", n.ID, err)
			}
		})
	}
}

// Right after an outage every other server looks silent, and stays a member. One that
// has started again meanwhile isn't the one that was known.
func TestSilenceAfterAnOutageRemovesNoMember(t *testing.T) {
	a := &App{}
	kept := func() int { return len(a.members.Load().nodes) }
	n := cluster.Node{ID: "other", Incarnation: "boot", Live: true}
	a.noteMembers([]cluster.Node{n}, time.Now(), true)
	n.Live = false
	if a.noteMembers([]cluster.Node{n}, time.Now(), false); kept() != 1 {
		t.Fatal("gone right after an outage")
	}
	restarted := n
	restarted.Incarnation = "next boot"
	if a.noteMembers([]cluster.Node{restarted}, time.Now(), false); kept() != 0 {
		t.Fatal("kept though it has started again")
	}
	n.Live = true
	a.noteMembers([]cluster.Node{n}, time.Now(), false)
	n.Live = false
	if a.noteMembers([]cluster.Node{n}, time.Now(), true); kept() != 0 {
		t.Fatal("kept though its silence counts")
	}
}
