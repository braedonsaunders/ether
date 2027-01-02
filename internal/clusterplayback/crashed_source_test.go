package clusterplayback

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nodewire"
	"github.com/braedonsaunders/ether/internal/placement"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/store"
)

// A server dies while another node converts for it, and nobody attaches the session
// before its placement lease runs out. The converter never restarts, so no new boot of
// it proves anything; the claim has to be freed by the converter's own answer.
func TestExpiredSessionOfACrashedSourceIsRetired(t *testing.T) {
	for _, tc := range []struct {
		name     string
		stopping bool // the server died after it had stopped the encoder
		stop     bool // the owner presses Stop on another server
		replaced bool // the source came back with a new boot
		retired  bool
	}{
		{"nothing is known", false, false, false, false},
		{"the source has a new boot", false, false, true, true},
		{"stopped while the source is silent", false, true, false, false},
		{"stopped and the source has a new boot", false, true, true, true},
		{"it died while it closed the session", true, false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testExpiredSessionOfACrashedSource(t, tc.stopping, tc.stop, tc.replaced, tc.retired)
		})
	}
}

func testExpiredSessionOfACrashedSource(t *testing.T, stopping, stop, replaced, want bool) {
	sourceID := nodewire.Identity{Cluster: "plex-composition", NodeID: "source", Boot: "source-boot"}
	workerID := nodewire.Identity{Cluster: sourceID.Cluster, NodeID: "worker", Boot: "worker-boot"}
	ownerID := nodewire.Identity{Cluster: sourceID.Cluster, NodeID: "owner", Boot: "owner-boot"}
	senderID := nodewire.Identity{Cluster: sourceID.Cluster, NodeID: "sender", Boot: "sender-boot"}
	guards := fixtureGuards(t, sourceID, workerID, ownerID, senderID)
	db := store.OpenTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	verifier := NewVerifier()
	ledger, err := placement.New(db, placement.Options{MaxSessions: 32, MaxLease: 10 * time.Minute, LockTimeout: time.Second}, verifier)
	if err != nil {
		t.Fatal(err)
	}
	encoder := &fixtureEncoder{}
	manager, err := playback.New(playback.Deps{Catalog: fixtureCatalog{}, Resolver: fixtureResolver{}, Engine: fixtureEngine{}, Transcoder: encoder, SelectProfile: func(core.ClientCaps, *core.User, string) core.QualityProfile { return core.QualityProfile{} }}, config.Defaults(t.TempDir()), playback.Options{SessionSurface: func(surface string) string {
		if surface == "plex" {
			return ""
		}
		return surface
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	access, err := playback.NewSourceAccess(manager, 32, 32)
	if err != nil {
		t.Fatal(err)
	}
	endpoints := map[nodewire.Identity]string{}
	endpoint := func(_ context.Context, id nodewire.Identity) (string, error) {
		ep, ok := endpoints[id]
		if !ok {
			return "", ErrDenied
		}
		return ep, nil
	}
	eligible := func(context.Context, nodewire.Identity, config.NodeRole) error { return nil }
	auth := &composedAuth{}
	base := Options{SurfacePolicy: testSessionPolicy, Delivery: testDeliveryPolicy(), DB: db, Placement: ledger, Endpoint: endpoint, Eligible: eligible, MemberRole: eligible, Capacity: 32, ClockBoundKnown: true, ClockSkew: time.Millisecond, Decide: func(core.MediaInfo, core.ClientCaps, core.DecideOptions) core.Decision {
		return core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, Container: "mpegts", AudioStream: -1, SubtitleStream: -1}
	}}
	sourceOpts := base
	sourceOpts.Self = sourceID
	sourceOpts.Guard = guards[0]
	sourceOpts.Roles = config.NodeRoles{config.RoleSource}
	sourceOpts.Playback = manager
	sourceOpts.SourceAccess = access
	sourceOpts.ActiveViewer = auth.ActiveUser
	sourceOpts.SourcePolicy = func(context.Context, *core.User, *core.PlaySession) error { return nil }
	source, err := NewRuntime(sourceOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	workerOpts := base
	workerOpts.Self = workerID
	workerOpts.Guard = guards[1]
	workerOpts.Roles = config.NodeRoles{config.RoleTranscode}
	workerOpts.Encoder = encoder
	worker, err := NewRuntime(workerOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Close()
	ownerOpts := base
	ownerOpts.Self = ownerID
	ownerOpts.Guard = guards[2]
	ownerOpts.Roles = config.NodeRoles{config.RoleServer, config.RoleDelivery}
	ownerOpts.LocalRecovery = &fakeLocalRecovery{startErr: core.ErrNotAvailable}
	owner, err := NewRuntime(ownerOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err = verifier.Bind(owner); err != nil {
		t.Fatal(err)
	}
	senderVerifier := NewVerifier()
	senderLedger, err := placement.New(db, placement.Options{MaxSessions: 32, MaxLease: 10 * time.Minute, LockTimeout: time.Second}, senderVerifier)
	if err != nil {
		t.Fatal(err)
	}
	senderOpts := base
	senderOpts.Placement = senderLedger
	senderOpts.Self = senderID
	senderOpts.Guard = guards[3]
	senderOpts.Roles = config.NodeRoles{config.RoleServer, config.RoleDelivery}
	sender, err := NewRuntime(senderOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	if err := senderVerifier.Bind(sender); err != nil {
		t.Fatal(err)
	}
	for i, r := range []*Runtime{source, worker, owner, sender} {
		server := httptest.NewUnstartedServer(r.Handler())
		server.TLS = guards[i].ServerTLS()
		server.StartTLS()
		defer server.Close()
		endpoints[r.o.Self] = server.URL
	}
	if err = ledger.SetPool(ctx, "plex-worker", config.RoleTranscode, 1); err != nil {
		t.Fatal(err)
	}
	if err = ledger.SetTarget(ctx, placement.Target{NodeID: workerID.NodeID, Boot: workerID.Boot}, config.NodeRoles{config.RoleTranscode}, map[config.NodeRole][]string{config.RoleTranscode: {"plex-worker"}}); err != nil {
		t.Fatal(err)
	}

	prepared, err := owner.PrepareSource(ctx, sourceID, PrepareRequest{Operation: "crashed-prepare", Viewer: 9, Key: core.MovieKey(1), Caps: core.ClientCaps{ClientID: "crashed-client"}, Protocol: "hls"})
	if err != nil {
		t.Fatal(err)
	}
	const id = "crashed-source"
	if _, err = owner.StartPreparedHLS(ctx, 9, prepared, core.HLSRequest{SessionID: id, Info: prepared.Info, Decision: core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, SubtitleStream: -1}}); err != nil {
		t.Fatal(err)
	}
	backend := encoder.session
	if stopping {
		owner.Stop(id)
		owner.mu.Lock()
		session := owner.executions[id].session
		owner.mu.Unlock()
		for i := 0; ; i++ {
			// The worker closes the encoder and its input after it has answered.
			err = session.RetireEncoderContext(ctx)
			worker.Cleanup()
			if err == nil {
				break
			}
			if i == 100 {
				t.Fatal(err)
			}
			time.Sleep(time.Millisecond)
		}
	}
	// The process that opened the source and coordinated the session is gone.
	// Another server takes the coordination over.
	delete(endpoints, sourceID)
	if _, err = db.ExecContext(ctx, `UPDATE clusterplayback_coordinators SET deadline=1 WHERE session=?`, id); err != nil {
		t.Fatal(err)
	}
	if stopping {
		// A stopped encoder can't be attached, not even while the lease lasts.
		for range 3 {
			_ = sender.Tick(ctx)
		}
		if record, err := senderLedger.Lookup(ctx, id); err != nil || record.Retired || !record.Authority {
			t.Fatalf("the session ended before its lease: %+v %v", record, err)
		}
	}
	if _, err = db.ExecContext(ctx, `UPDATE placement_sessions SET deadline=1 WHERE session=?`, id); err != nil {
		t.Fatal(err)
	}
	if stop {
		sender.Stop(id)
	}
	if replaced {
		now := time.Now().UnixMilli()
		if _, err = db.ExecContext(ctx, `INSERT INTO cluster_nodes(id,incarnation,started_at,last_seen) VALUES(?,?,?,?)`, sourceID.NodeID, "source-next-boot", now, now); err != nil {
			t.Fatal(err)
		}
	}
	retired := false
	for i := 0; i < 50 && !retired; i++ {
		_ = sender.Tick(ctx)
		worker.Cleanup()
		record, err := senderLedger.Lookup(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		retired = record.Retired
		time.Sleep(time.Millisecond)
	}
	if !sender.ownsCoordination(ctx, id) && !retired {
		t.Fatal("the surviving server never took the session over")
	}
	var claims int
	if err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM placement_claims`).Scan(&claims); err != nil || (claims == 0) != retired {
		t.Fatalf("%d claims, retired %t: %v", claims, retired, err)
	}
	if retired != want {
		t.Fatalf("retired %t, want %t", retired, want)
	}
	if retired && (!channelDone(backend.EncoderDone()) || backend.EncoderErr() != nil) {
		t.Fatal("the claim was freed before the encoder ended")
	}
}
