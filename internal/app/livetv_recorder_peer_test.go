package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/store"
)

func recordingPeers(t *testing.T, account func(context.Context) (*core.User, error)) (*App, *App) {
	t.Helper()
	t.Setenv(config.AcceptRemoteTranscodesEnv, "")
	base := setupTestAppConfigured(t, true, Options{}, func(c *config.Config) { c.Server.InternalAddress = "https://127.0.0.1" })
	nodes := []cluster.Node{cardMember(t, "entry", false), cardMember(t, "worker", true)}
	members := func() []cluster.Node { return nodes }
	ca, key := privateIssuerFiles(t, t.TempDir())
	db := store.OpenTest(t)
	var apps []*App
	for i, n := range nodes {
		a := cardServer(t, base, n.ID, members)
		a.db = db
		a.opts.DataDir = t.TempDir()
		a.deployment = &deploymentRuntime{settings: clusterconfig.Deployment{CAFile: ca, CAKeyFile: key, RootsFile: ca, InternalAddress: n.InternalAddress}}
		if err := a.buildPrivateCredentials(); err != nil {
			t.Fatal(err)
		}
		a.deployment.autoManaged = true
		a.deployment.protocol.Store(1)
		s, err := livetv.New(livetv.Options{Node: n.ID, DB: db, Sealer: base.cfg, Clustered: func() bool { return true }, DVR: a.liveTVDVRSettings, InputUser: account, RemoveRemoteRecording: a.removeRemoteRecording, StopRecording: a.stopRemoteRecording, WorkAllowed: func() bool { return i == 1 }})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close(); a.background.Close() })
		a.livetv = s
		nodes[i].Caps.LiveTVRecorder = s.RecorderTag()
		nodes[i].Incarnation = a.cluster.Self().Incarnation
		a.liveDVRLibrary = &dvrLibrary{a: a, store: dvr.NewStore(db, time.Now)}
		apps = append(apps, a)
	}
	worker := apps[1]
	remote := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r, peer, err := privateRequest(worker.deployment.guard, r)
		if err != nil {
			http.Error(w, err.Error(), 403)
			return
		}
		worker.receiveLiveTVWorker(w, r, peer)
	}))
	remote.TLS = worker.deployment.guard.ServerTLS()
	remote.StartTLS()
	t.Cleanup(remote.Close)
	nodes[1].InternalAddress = remote.URL
	for _, a := range apps {
		a.noteMembers(nodes, time.Now(), true)
	}
	return apps[0], worker
}

func TestLiveCardStopRecording(t *testing.T) {
	ctx := t.Context()
	claimed := make(chan context.Context, 1)
	var jobs atomic.Pointer[dvr.Store]
	entry, worker := recordingPeers(t, func(ctx context.Context) (*core.User, error) {
		// Channel setup and the planner can request this account before
		// startDue. Wait only in the recorder after it acquires the lease.
		if perftrace.Origin(ctx) != "live tv recordings" {
			return &core.User{ID: 1, IsOwner: true}, nil
		}
		if st := jobs.Load(); st != nil {
			if _, err := st.ActiveLease(ctx, "stop"); err == nil {
				select {
				case claimed <- ctx:
				case <-ctx.Done():
				}
				<-ctx.Done()
				return nil, ctx.Err()
			}
		}
		return &core.User{ID: 1, IsOwner: true}, nil
	})
	jobs.Store(worker.liveDVRLibrary.store)
	ch, err := worker.livetv.SaveChannel(ctx, livetv.Channel{Name: "News", Number: "1", Kind: "iptv", Enabled: true, StreamURL: "http://127.0.0.1:1/live.ts"})
	if err != nil {
		t.Fatal(err)
	}
	worker.livetv.ReconcileEnabled()
	job := dvr.Job{ID: "stop", UserID: 1, Programme: dvr.Programme{ID: "show", ChannelID: ch.ID, Title: "News", Start: time.Now(), End: time.Now().Add(time.Hour)}}
	if err := entry.liveDVRLibrary.store.InsertJob(ctx, &job); err != nil {
		t.Fatal(err)
	}
	worker.livetv.WakeRecorder()
	var running context.Context
	select {
	case running = <-claimed:
	case <-time.After(15 * time.Second):
		t.Fatal("job not claimed")
	}
	if err := entry.stopRemoteRecording(ctx, worker.livetv.RecorderTag(), job.ID, "old"); err == nil || running.Err() != nil {
		t.Fatal("stale stop accepted")
	}
	w := httptest.NewRecorder()
	entry.livetv.Handler().ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodDelete, "/dvr/jobs/"+job.ID, nil))
	if w.Code != 200 || running.Err() == nil {
		t.Fatal(w.Code, w.Body.String(), running.Err())
	}
}
