package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/nodecontrol"
)

// A recording that begins in a moment holds every change back that restarts Ether, and
// the server goes on taking viewers.
func TestARecordingHoldsBackWhatRestartsEther(t *testing.T) {
	a := setupTestApp(t, true)
	if n := a.restartActive(); n != 0 {
		t.Fatalf("restartActive = %d with nothing going on", n)
	}
	at := time.Now().Add(3 * time.Minute)
	job := dvr.Job{UserID: 1, Status: dvr.JobScheduled, Programme: dvr.Programme{ID: "p", ChannelID: "c", Title: "Show", Start: at, End: at.Add(time.Hour)}}
	jobs := dvr.NewStore(a.db, time.Now)
	if err := jobs.InsertJob(t.Context(), &job); err != nil {
		t.Fatal(err)
	}
	if n := a.restartActive(); n != 1 {
		t.Fatalf("restartActive = %d before a recording, want 1", n)
	}
	s := a.opts.clusterSetup
	apply := func(want int) {
		t.Helper()
		w := httptest.NewRecorder()
		a.clusterSetupHandler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/setup/apply", strings.NewReader(`{"mode":"create","databaseUrl":"postgres://db/ether"}`)))
		if w.Code != want || (want == http.StatusConflict) != strings.Contains(w.Body.String(), inUse) {
			t.Fatalf("setup: %d %s", w.Code, w.Body)
		}
	}
	apply(http.StatusConflict)
	if a.nodeDraining() || s.checking || s.request != nil || len(s.stop) != 0 {
		t.Fatal("the refused change left the server closed to viewers")
	}
	port := a.cfg.Get().Server.Port
	if err := a.frontends.control.PutSettings(t.Context(), "plex", map[string]any{"port": float64(freePort(t))}); err == nil || err.Error() != inUse {
		t.Fatalf("change of the port: %v", err)
	}
	if got := a.cfg.Get().Server.Port; got != port {
		t.Fatalf("port = %d, want %d", got, port)
	}
	if _, err := jobs.CancelJob(t.Context(), job.ID); err != nil {
		t.Fatal(err)
	}
	apply(http.StatusAccepted)
}

// The same for a database that is to be shared with other servers.
func TestAViewerHoldsBackADatabaseChange(t *testing.T) {
	url := firstRunSchemaURL(t)
	t.Setenv(config.DatabaseURLEnv, "")
	t.Setenv(config.DatabaseModeEnv, "")
	a := setupTestAppConfigured(t, true, Options{}, func(c *config.Config) {
		c.Database = config.Database{Driver: config.DatabasePostgres, URL: url, Mode: config.DatabaseModeStandalone}
	})
	a.opts.clusterSetup.move = &databaseMove{status: databaseMoveStatus{State: "idle"}}
	a.restart.active = func() int { return 1 }
	w := httptest.NewRecorder()
	a.handleDatabaseTransition("promote")(w, httptest.NewRequest(http.MethodPost, "/promote", nil))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), inUse) || a.nodeDraining() {
		t.Fatalf("%d %s, draining %t", w.Code, w.Body, a.nodeDraining())
	}
}

// A new role waits for the last viewer. Until then the server keeps the role it has,
// as it gives Live TV up with the old one, and it takes viewers unless another does.
func TestANewRoleWaitsForTheLastViewer(t *testing.T) {
	t.Setenv(config.NodeRolesEnv, "")
	dir := t.TempDir()
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	if err := cfg.Update(func(c *config.Config) error { c.SetupComplete = true; return nil }); err != nil {
		t.Fatal(err)
	}
	poll, grace := roleChangePollInterval, roleChangePropagationGrace
	roleChangePollInterval, roleChangePropagationGrace = time.Millisecond, 0
	defer func() { roleChangePollInterval, roleChangePropagationGrace = poll, grace }()
	self := cluster.Node{ID: "a", Name: "a", Live: true}
	fc := &fakeActionCluster{self: self, nodes: []cluster.Node{self}}
	watching := make(chan int, 1)
	watching <- 1
	count := func() int { n := <-watching; watching <- n; return n }
	a := &App{opts: Options{DataDir: dir}, cfg: cfg, cluster: fc, egress: &egressIP{}, log: quietLog()}
	a.restart.active = count
	ctx, cancel := context.WithCancel(t.Context())
	a.bindRestart(ctx, cancel)
	target := nodeControlTarget{a}
	ask := func(roles config.NodeRoles) {
		t.Helper()
		if code := target.Apply(ctx, nodecontrol.Patch{Roles: &roles}); code != "" {
			t.Fatal(code)
		}
	}
	until := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(time.Minute); !ok(); time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal(what)
			}
		}
	}
	pending := func() bool { o, _ := target.Observe(); return o.RoleRestartPending }

	server := config.NodeRoles{config.RoleServer}
	ask(server)
	if !pending() || a.nodeDraining() || !cfg.Get().Server.NodeRoles.FullServer() {
		t.Fatalf("with a viewer: pending %t, draining %t, roles %v", pending(), a.nodeDraining(), cfg.Get().Server.NodeRoles)
	}
	fc.mu.Lock()
	fc.nodes = append(fc.nodes, cluster.Node{ID: "b", Name: "b", Live: true})
	fc.mu.Unlock()
	until("another server takes the viewers, and this one still does", a.nodeDraining)
	ask(nil) // the owner thinks again
	until("the wish taken back still waits", func() bool { return !pending() && !a.nodeDraining() })

	ask(server)
	until("not draining", a.nodeDraining)
	if ctx.Err() != nil || !cfg.Get().Server.NodeRoles.FullServer() {
		t.Fatal("the new role came over a viewer")
	}
	<-watching
	watching <- 0
	<-ctx.Done()
	if got := cfg.Get().Server.NodeRoles; !slices.Equal(got, server) {
		t.Fatalf("roles after the last viewer = %v", got)
	}
}

// A new role that waits for the last viewer survives a restart for another reason, and
// one that can't start is given back.
func TestAWaitingRoleIsTakenAtTheNextStart(t *testing.T) {
	t.Setenv(config.NodeRolesEnv, "")
	dir := t.TempDir()
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	server := config.NodeRoles{config.RoleServer}
	a := &App{opts: Options{DataDir: dir}, cfg: cfg, log: quietLog()}
	roles := func(what string, want config.NodeRoles) {
		t.Helper()
		if got := cfg.Get().Server.NodeRoles; !nodeRolesEqual(got, want) {
			t.Fatalf("%s: roles %v, want %v", what, got, want)
		}
	}
	a.takeWaitingRoles()
	roles("nothing waits", nil)
	if err := a.markRoles(server); err != nil {
		t.Fatal(err)
	}
	a.takeWaitingRoles()
	roles("the wish", server)
	if err := a.markRoles(server); err != nil {
		t.Fatal(err)
	}
	a.takeWaitingRoles()
	roles("taken back", server)
	if err := writeRolePendingMarker(dir, config.NodeRoles{config.RoleLiveTV}, nil); err != nil {
		t.Fatal(err)
	}
	a.takeWaitingRoles()
	roles("a wish from before another change", server)

	dir = t.TempDir()
	if err := writeRolePendingMarker(dir, nil, server); err != nil {
		t.Fatal(err)
	}
	// Such a server needs a shared database, and this one has none.
	if started, err := New(t.Context(), Options{DataDir: dir, Logger: quietLog()}); err == nil {
		started.Close()
		t.Fatal("the start did not take the role that waits")
	}
	after, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer after.Close()
	if got := after.Get().Server.NodeRoles; !got.FullServer() {
		t.Fatalf("roles after a start that failed: %v", got)
	}
}
