package app

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/config"
)

func TestLiveTVOnlyNodeAdvertisesPrivateReadiness(t *testing.T) {
	ctx := t.Context()
	pgURL := clusterSchemaURL(t)
	t.Setenv("ETHER_DEPLOYMENT_FILE", "")
	t.Setenv(config.DatabaseURLEnv, "")
	t.Setenv(config.NodeRolesEnv, "")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	serverDir := t.TempDir()
	serverConfig, err := config.Open(serverDir)
	if err != nil {
		t.Fatal(err)
	}
	defer serverConfig.Close()
	if err := serverConfig.Update(func(c *config.Config) error {
		c.SetupComplete = true
		c.Database = config.Database{Driver: config.DatabasePostgres, URL: pgURL}
		c.Transcode.FFmpegPath = "/not-installed/ffmpeg"
		c.Plex.RemoteAccess = false
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	server, err := New(ctx, Options{DataDir: serverDir, Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	if err := server.startCluster(ctx); err != nil {
		t.Fatal(err)
	}
	token, _, err := clusterconfig.NewToken(ctx, server.db, server.cfg, pgURL, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	workerDir := t.TempDir()
	if _, err := clusterconfig.Join(ctx, clusterconfig.JoinOptions{DataDir: workerDir, Token: token.String()}); err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.NodeRolesEnv, string(config.RoleLiveTV))
	workerConfig, err := config.Open(workerDir)
	if err != nil {
		t.Fatal(err)
	}
	defer workerConfig.Close()
	if err := workerConfig.Update(func(c *config.Config) error {
		c.Server.InternalAddress = "https://127.0.0.1"
		c.Server.PrivatePort = 0
		c.Transcode.FFmpegPath = "/not-installed/ffmpeg"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	worker, err := New(ctx, Options{DataDir: workerDir, Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Close()
	if err := worker.startCluster(ctx); err != nil {
		t.Fatal(err)
	}
	defer worker.startLiveTVPlacement(ctx)()
	stopPrivate, err := worker.startPrivateRuntime(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer stopPrivate()

	workerID := worker.cluster.Self().ID
	waitForAdvertisement := func(assigned bool) {
		t.Helper()
		wait, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			nodes, err := server.cluster.AllNodes(wait)
			if err != nil {
				t.Fatalf("read cluster membership: %v", err)
			}
			for _, node := range nodes {
				if node.ID == workerID && node.Live && node.ProtocolVersion != 0 && node.InternalAddress != "" &&
					node.Caps.Roles.Has(config.RoleLiveTV) && node.Caps.LiveTVWorker == assigned {
					if _, ok := findLiveTVWorker(nodes, workerID, false); ok != assigned {
						t.Fatalf("worker selectable = %t, assigned = %t", ok, assigned)
					}
					return
				}
			}
			select {
			case <-wait.Done():
				t.Fatalf("Live TV node did not advertise readiness (assigned = %t)", assigned)
			case <-ticker.C:
			}
		}
	}
	waitForAdvertisement(true)
	if err := server.cfg.RefreshShared(ctx); err != nil {
		t.Fatal(err)
	}
	if got := server.cfg.Get().LiveTV.NodeID; got != workerID {
		t.Fatalf("automatic Live TV placement = %q, want %q", got, workerID)
	}
	if err := server.cfg.Update(func(c *config.Config) error {
		c.LiveTV.NodeID = ""
		c.LiveTV.ServerNodes = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := worker.cfg.RefreshShared(ctx); err != nil {
		t.Fatal(err)
	}
	waitForAdvertisement(false)
}

func TestLiveTVPlacementNeverSelectsAnUnassignedWorker(t *testing.T) {
	worker := cluster.Node{
		ID: "placed", Live: true, ProtocolVersion: 1, InternalAddress: "https://placed",
		Caps: cluster.Caps{Roles: config.NodeRoles{config.RoleLiveTV}, LiveTVWorker: true},
	}
	backup := worker
	backup.ID = "other"
	for _, test := range []struct {
		name     string
		change   func(*cluster.Node)
		existing bool
		want     bool
	}{
		{name: "ready", want: true},
		{name: "offline", change: func(n *cluster.Node) { n.Live = false }},
		{name: "not assigned", change: func(n *cluster.Node) { n.Caps.LiveTVWorker = false }},
		{name: "without private transport", change: func(n *cluster.Node) { n.ProtocolVersion = 0 }},
		{name: "draining", change: func(n *cluster.Node) { n.Draining = true }},
		{name: "existing stream while draining", change: func(n *cluster.Node) { n.Draining = true }, existing: true, want: true},
		{name: "full server", change: func(n *cluster.Node) { n.Caps.Roles = nil }},
	} {
		t.Run(test.name, func(t *testing.T) {
			placed := worker
			if test.change != nil {
				test.change(&placed)
			}
			selected, ok := findLiveTVWorker([]cluster.Node{backup, placed}, placed.ID, test.existing)
			if ok != test.want || (ok && selected.ID != placed.ID) {
				t.Fatalf("found %q, available %t, want placed worker available %t", selected.ID, ok, test.want)
			}
		})
	}
}
