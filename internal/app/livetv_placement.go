package app

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/lifecycle"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/stats"
	"github.com/braedonsaunders/ether/internal/store"
)

const liveTVPlacementLock = "live-tv-placement"

func (a *App) buildLiveTVRole(ctx context.Context, cfg config.Config) error {
	var err error
	if a.safety, err = safety.New(ctx, a.db); err != nil {
		return err
	}
	defer func() {
		a.closers = append(a.closers, a.safety.Close)
		if a.users != nil {
			a.closers = append(a.closers, a.users.Close)
		}
	}()
	a.libProfiles = newLibraryProfiles(a)
	a.applyOutbound(cfg)
	cfg.Cache = cfg.EffectiveCache()
	for _, build := range []func(context.Context, config.Config) error{
		a.buildCatalogue,
		a.buildIdentity,
		a.buildSessionEvents,
		a.buildPersonalization,
		a.buildSources,
		a.buildPlayback,
	} {
		if err := build(ctx, cfg); err != nil {
			return err
		}
	}
	a.safety.SetContextCatalogPolicy(a.catalog.VisibleForViewerContext, a.catalog.DiscoveryVisibleForViewerContext)
	a.safety.SetOwnerTags(a.catalog)
	a.buildUploadBudget()
	a.stats = stats.New(a.db, stats.Options{AsyncObservations: true, Availability: a.dbAvail, NodeID: a.clusterNodeID(), LiveSessions: a.placedViewingSessions, OwnsLiveSamples: a.liveTVWorkAllowed, Logger: a.log.With("component", "stats")})
	a.closers = append(a.closers, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = a.stats.Close(ctx)
		a.stats.WaitForShutdown()
	})
	if err := a.buildLiveTV(); err != nil {
		return err
	}
	a.extendRT = &extendRuntime{registry: extend.New(), tools: tools.NewCatalogue()}
	a.pluginsRT, err = a.buildPlugins(ctx, cfg)
	a.optionalStartup(ctx, "plugins", "Add-ons", err)
	a.buildDVRLibrary(ctx)
	if a.livetv != nil {
		a.liveTVOwnerHandler = a.livetv.Handler()
		a.liveTVOnAirHandler = a.onair.Handler()
	}
	a.cfg.SetNotifier(a.cluster)
	bus := a.clusterNode()
	a.users.SetBus(bus)
	a.safety.SetBus(bus)
	a.catalog.SetViewerRulesBus(bus)
	a.catalog.SetLibraryMembershipBus(bus)
	a.personalize.SetBus(bus)
	a.resolver.SetBus(bus)
	a.debrid.SetCluster(bus)
	a.closers = append(a.closers, func() {
		a.catalog.SetViewerRulesBus(nil)
		a.catalog.SetLibraryMembershipBus(nil)
		a.personalize.SetBus(nil)
		a.resolver.SetBus(nil)
		a.debrid.SetCluster(nil)
	})
	a.cfg.Subscribe(func(c config.Config) {
		a.applyOutbound(c)
		a.catalog.UpdateConfig(c.Catalog)
		a.llm.UpdateConfig(c.LLM)
		a.playback.SetConfig(c)
		if a.transcoder != nil {
			a.transcoder.UpdateConfig(c.Transcode)
		}
	})
	if a.deployment.autoManaged {
		return a.buildAutoSpecialistPrivate(ctx, cfg)
	}
	if err := a.buildPrivateCredentials(); err != nil {
		return err
	}
	return a.buildClusterPlayback(ctx, cfg)
}

func (a *App) liveTVWorkAllowed() bool {
	if !a.clustered() {
		return true
	}
	wanted, _ := a.liveTVWanted()
	return wanted && a.liveTVWorker.Load() && !a.dbAvail.Down()
}

// admitLiveTVWork binds provider operations and local owner requests to
// placement, including work started outside the private HTTP handler.
func (a *App) admitLiveTVWork(ctx context.Context) (context.Context, func(), error) {
	if !a.clustered() {
		return ctx, func() {}, nil
	}
	requests := a.liveTVRequests.Load()
	if requests == nil || !a.liveTVWorkAllowed() {
		return nil, nil, core.ErrNotAvailable
	}
	ctx, done, ok := requests.Enter(ctx)
	if !ok {
		return nil, nil, core.ErrNotAvailable
	}
	return ctx, done, nil
}

func (a *App) liveTVWanted() (wanted, dedicated bool) {
	cfg := a.cfg.Get()
	if cfg.LiveTV.NodeID == "" {
		return cfg.Server.NodeRoles.FullServer(), false
	}
	return cfg.Server.NodeRoles.Has(config.RoleLiveTV) && cfg.LiveTV.NodeID == a.cluster.Self().ID, true
}

func liveTVPlacementSupported(nodes []cluster.Node) bool {
	return !slices.ContainsFunc(nodes, func(n cluster.Node) bool {
		return n.ServerEligible() && !n.Caps.LiveTVPlacement
	})
}

func liveTVPlacementCandidate(n cluster.Node) bool {
	return n.Live && !n.Draining && n.Caps.LiveTVPlacement &&
		n.Caps.Roles.Validate() == nil && n.Caps.Roles.Has(config.RoleLiveTV) &&
		n.ProtocolVersion != 0 && n.InternalAddress != ""
}

// A ready specialist can fill an unset placement. The shared config update
// checks the current database value again so two candidates cannot overwrite
// each other or an owner's explicit selection.
func (a *App) autoAssignLiveTV(ctx context.Context) {
	cfg := a.cfg.Get()
	if cfg.LiveTV.NodeID != "" || cfg.LiveTV.ServerNodes || !cfg.SetupComplete ||
		!cfg.Server.NodeRoles.Has(config.RoleLiveTV) || a.privateProtocol() == 0 || a.dbAvail.Down() {
		return
	}
	self := a.cluster.Self().ID
	nodes, err := a.cluster.AllNodes(ctx)
	if err != nil || !liveTVPlacementSupported(nodes) || !slices.ContainsFunc(nodes, func(n cluster.Node) bool {
		return n.ID == self && liveTVPlacementCandidate(n)
	}) {
		return
	}
	if err := a.cfg.Update(func(c *config.Config) error {
		if c.LiveTV.NodeID == "" && !c.LiveTV.ServerNodes && c.SetupComplete {
			c.LiveTV.NodeID = self
		}
		return nil
	}); err != nil {
		a.log.Warn("assign Live TV worker", "error", err)
	}
}

// The default mode allows the existing local service on each full server. A
// dedicated worker takes the same lock exclusively, after those workers drain.
// Neither draining nor losing the chosen node removes the saved placement.
func (a *App) startLiveTVPlacement(ctx context.Context) func() {
	if !a.clustered() || a.livetv == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		var unlock func()
		stop := func() {
			if unlock == nil {
				return
			}
			a.liveTVWorker.Store(false)
			requests := a.liveTVRequests.Swap(nil)
			var drained <-chan struct{}
			if requests != nil {
				drained = requests.Stop()
			}
			a.onair.SetEnabled(false)
			if drained != nil {
				<-drained
			}
			// Stop sessions after their admitted creators have exited.
			a.livetv.ReconcileEnabled()
			unlock()
			unlock = nil
		}
		defer stop()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			a.autoAssignLiveTV(ctx)
			wanted, dedicated := a.liveTVWanted()
			if !wanted || a.dbAvail.Down() {
				stop()
			} else if unlock == nil {
				try := store.TrySharedSessionLock
				if dedicated {
					try = store.TrySessionLock
				}
				attempt, cancel := context.WithTimeout(ctx, time.Second)
				release, acquired, err := try(attempt, a.db, liveTVPlacementLock)
				cancel()
				if err == nil && acquired {
					unlock = release
					a.liveTVRequests.Store(&lifecycle.Group{})
					a.liveTVWorker.Store(true)
					a.livetv.ReconcileEnabled()
					a.onair.SetEnabled(a.livetv.Enabled())
					if pg, ok := a.cluster.(*cluster.Postgres); ok {
						pg.Beat()
					}
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return func() { cancel(); <-done }
}

type clusterLiveTVStatus struct {
	NodeID     string `json:"nodeId"`
	Available  bool   `json:"available"`
	Sessions   int    `json:"sessions"`
	Recordings int    `json:"recordings"`
}

func (a *App) setClusterLiveTVPlacement(w http.ResponseWriter, r *http.Request) {
	access, _ := admin.RequestAccess(r.Context())
	if !access.Owner {
		http.Error(w, "Access denied", http.StatusForbidden)
		return
	}
	if !a.clustered() || !a.cfg.Get().SetupComplete || !a.cfg.OperatorPolicy().Allows(operatorpolicy.LiveTV) {
		http.Error(w, "Live TV placement is unavailable", http.StatusConflict)
		return
	}
	var in struct {
		NodeID *string `json:"nodeId"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in); err != nil || in.NodeID == nil {
		http.Error(w, "Choose a Live TV node", http.StatusBadRequest)
		return
	}
	if id := *in.NodeID; id != "" {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		nodes, err := a.cluster.AllNodes(ctx)
		if err != nil {
			http.Error(w, "Could not check the cluster", http.StatusServiceUnavailable)
			return
		}
		if !liveTVPlacementSupported(nodes) {
			http.Error(w, "Update the other servers before placing Live TV", http.StatusConflict)
			return
		}
		if !slices.ContainsFunc(nodes, func(n cluster.Node) bool {
			return n.ID == id && liveTVPlacementCandidate(n)
		}) {
			http.Error(w, "The Live TV node is unavailable", http.StatusConflict)
			return
		}
	}
	if err := a.cfg.Update(func(c *config.Config) error {
		c.LiveTV.NodeID = *in.NodeID
		c.LiveTV.ServerNodes = *in.NodeID == ""
		return nil
	}); err != nil {
		http.Error(w, "Could not save Live TV placement", http.StatusServiceUnavailable)
		return
	}
	a.wakePrivateReconcile()
	w.WriteHeader(http.StatusNoContent)
}
