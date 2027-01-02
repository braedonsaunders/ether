package clusterplayback

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/nodewire"
	"github.com/braedonsaunders/ether/internal/placement"
)

func TestFilmCardDoesNotRetryADeadPort(t *testing.T) {
	db := openFixtureDB(t)
	ledger, err := placement.New(db, placement.Options{MaxSessions: 16, MaxLease: time.Minute, LockTimeout: fixtureSQLBudget()}, NewVerifier())
	if err != nil {
		t.Fatal(err)
	}
	front := nodewire.Identity{Cluster: "home", NodeID: "one", Boot: "boot-one"}
	card := nodewire.Identity{Cluster: "home", NodeID: "two", Boot: "boot-two"}
	guards := fixtureGuards(t, front, card)
	allow := func(context.Context, nodewire.Identity, config.NodeRole) error { return nil }
	var ports nodewire.WorkerPorts
	endpoint := "https://127.0.0.1:1"
	options := Options{WorkerPorts: &ports,
		SurfacePolicy: testSessionPolicy, Delivery: testDeliveryPolicy(), DB: db, Placement: ledger,
		Capacity: 16, ClockBoundKnown: true, ClockSkew: time.Millisecond, Eligible: allow, MemberRole: allow,
		Endpoint: func(context.Context, nodewire.Identity) (string, error) { return endpoint, nil },
		Self:     front, Guard: guards[0], FullServerOffload: true,
	}
	rt, err := NewRuntime(options)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	ctx := t.Context()
	if err := ledger.SetPool(ctx, "node:two", config.RoleTranscode, 2); err != nil {
		t.Fatal(err)
	}
	target := placement.Target{NodeID: card.NodeID, Boot: card.Boot}
	if err := ledger.SetTarget(ctx, target, config.NodeRoles{config.RoleTranscode}, map[config.NodeRole][]string{config.RoleTranscode: {"node:two"}}); err != nil {
		t.Fatal(err)
	}
	// The context also reaches the database, which opens connections of its own:
	// only those to the card's server count.
	var attempts atomic.Int32
	var counted atomic.Value
	counted.Store(endpoint)
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		ConnectStart: func(_, address string) {
			if "https://"+address == counted.Load() {
				attempts.Add(1)
			}
		},
	})
	if _, _, _, _, err := rt.selectTarget(ctx, fullServerVideoTranscodeRequest("unprobed"), front); err == nil || attempts.Load() != 0 {
		t.Fatal("unprobed worker contacted")
	}
	ports.Probed(card.NodeID, card.Boot, "https://127.0.0.1:1", time.Now(), true)
	for _, id := range []string{"first", "second"} {
		if _, _, _, _, err := rt.selectTarget(ctx, fullServerVideoTranscodeRequest(id), front); err == nil {
			t.Fatal("chose an unreachable card")
		}
		if n := attempts.Load(); n != 1 {
			t.Errorf("after %s film made %d connections, want 1 total", id, n)
		}
	}

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	srv.TLS = guards[1].ServerTLS()
	srv.StartTLS()
	defer srv.Close()
	endpoint = srv.URL
	counted.Store(endpoint)
	ports.Probed(card.NodeID, card.Boot, endpoint, time.Now(), true)
	// A card that takes the request and does not answer is asked a second time,
	// and then left alone like a dead one. Either way the answer says why.
	for _, want := range []struct{ id, why string }{
		{"hung", "server two: no answer in time, asked twice"},
		{"skip", "server two: its private port has not answered a check"},
	} {
		if _, _, _, _, err := rt.selectTarget(ctx, fullServerVideoTranscodeRequest(want.id), front); err == nil || !strings.Contains(err.Error(), want.why) || attempts.Load() != 3 || ports.Ready(card.NodeID, card.Boot, endpoint) {
			t.Fatalf("hung admission %q, attempts %d, error %v", want.id, attempts.Load(), err)
		}
	}

	// A server that can convert the film itself asks once, and does not set the
	// card aside for missing the short limit.
	options.LocalAccepting = func() bool { return true }
	options.LocalConverting = func(string, string) int { return 1 }
	busy, err := NewRuntime(options)
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	ports.Probed(card.NodeID, card.Boot, endpoint, time.Now(), true)
	_, _, _, _, err = busy.selectTarget(ctx, fullServerVideoTranscodeRequest("hurried"), front)
	if err == nil || !strings.Contains(err.Error(), "server two: no answer in time") || strings.Contains(err.Error(), "asked twice") || attempts.Load() != 4 || !ports.Ready(card.NodeID, card.Boot, endpoint) {
		t.Fatalf("hurried admission: attempts %d, port ready %v, error %v", attempts.Load(), ports.Ready(card.NodeID, card.Boot, endpoint), err)
	}
}
