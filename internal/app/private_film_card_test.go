package app

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
)

func TestFilmCardAutomaticAdmission(t *testing.T) {
	card := newTestTranscodeManagerForNodeControl(t, true)
	for _, tc := range []struct {
		name       string
		env        string
		peer, want bool // want: this server converts for the other
	}{
		{"alone", "", false, false}, {"with older full server", "", true, true}, {"environment veto", "false", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(config.AcceptRemoteTranscodesEnv, tc.env)
			cfg, err := config.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer cfg.Close()
			if err := cfg.Update(func(c *config.Config) error { c.Server.InternalAddress = "https://127.0.0.1"; return nil }); err != nil {
				t.Fatal(err)
			}
			nodes := []cluster.Node{{ID: "one", Live: true}}
			if tc.peer {
				nodes = append(nodes, cluster.Node{ID: "old", Live: true})
			}
			c := fakeClusteredPG{cluster.NewSolo(cluster.Local{Identity: cluster.Identity{NodeID: "one"}}, nil)}
			a := &App{cfg: cfg, cluster: &stubMembership{Cluster: c, nodes: func() []cluster.Node { return nodes }}, deployment: &deploymentRuntime{autoManaged: true}, egress: &egressIP{}, transcoder: card}
			worker := newSharedRemoteEncoder(a)
			// The connection needs only the other server; sharing the card can be refused.
			if yes, known := a.clusterWantsAutoPrivate(t.Context()); !known || yes != tc.peer {
				t.Errorf("listener requested %t known %t", yes, known)
			}
			if got := a.nodeCaps(); got.AcceptRemoteTranscodes != tc.want || !got.HardwareEncoderWorking {
				t.Errorf("advertised accepting %t hardware %t", got.AcceptRemoteTranscodes, got.HardwareEncoderWorking)
			}
			if a.localAcceptingRemoteTranscodes() != tc.want || worker.accepting() != tc.want {
				t.Errorf("local preference %t worker %t", a.localAcceptingRemoteTranscodes(), worker.accepting())
			}
			if cfg.Get().Transcode.AcceptRemoteTranscodes {
				t.Fatal("configuration changed")
			}
			if tc.env == "false" && a.automaticSharing() {
				t.Fatal("environment veto ignored")
			}
			if tc.want {
				a.draining.Store(true)
				if a.localAcceptingRemoteTranscodes() || worker.accepting() {
					t.Error("accepts work while draining")
				}
				a.draining.Store(false)
				nodes = nodes[:1]
				if want, _ := a.clusterWantsAutoPrivate(t.Context()); want || a.nodeCaps().AcceptRemoteTranscodes || worker.accepting() {
					t.Error("last peer left but capacity still advertised")
				}
			}
		})
	}
}
