package app

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/nodewire"
)

func TestLiveCardPortlessRecording(t *testing.T) {
	t.Setenv(config.AcceptRemoteTranscodesEnv, "")
	ctx := t.Context()
	base := setupTestAppConfigured(t, true, Options{}, func(c *config.Config) { c.Server.InternalAddress = "https://127.0.0.1" })
	var seq atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".ts") {
			io.WriteString(w, "data")
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:%d\n#EXTINF:4,\n%s.ts\n", seq.Add(1), r.URL.Path)
	}))
	defer up.Close()
	now := time.Now().Truncate(time.Second)
	clock := func() time.Time { return now }
	nodes := []cluster.Node{cardMember(t, "public", false), cardMember(t, "card", true)}
	for i := range nodes {
		nodes[i].InternalAddress = ""
		nodes[i].ProtocolVersion = 0
	}
	members := func() []cluster.Node { return nodes }
	apps := make([]*App, 2)
	for i, n := range nodes {
		dir := t.TempDir()
		s, err := livetv.New(manualRecorder(livetv.Options{DB: base.db, Sealer: base.cfg, Now: clock, Node: n.ID, Clustered: func() bool { return true }, DVR: func() livetv.DVRSettings { return livetv.DVRSettings{Dir: dir} }}))
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		a := cardServer(t, base, n.ID, members)
		a.livetv = s
		a.egress = &egressIP{}
		if i == 1 {
			a.transcoder = newTestTranscodeManagerForNodeControl(t, true)
		}
		nodes[i].Caps = a.nodeCaps()
		apps[i] = a
	}
	a := apps[0]
	s := a.livetv
	if _, err := s.ImportSource(ctx, livetv.Source{ID: "one", Name: "One", LoginPool: true, Account: &livetv.ProviderAccount{Status: "Active", CheckedAt: time.Now(), MaxConnections: 1}, MaxConnections: 1, TuneGapSeconds: -1, Playlist: "#EXTM3U\n#EXTINF:-1,A\n" + up.URL + "/a.m3u8\n#EXTINF:-1,B\n" + up.URL + "/b.m3u8\n"}); err != nil {
		t.Fatal(err)
	}
	channels, err := s.Channels(ctx)
	if err != nil || len(channels) != 2 {
		t.Fatal(err, channels)
	}
	st := dvr.NewStore(base.db, clock)
	j := dvr.Job{UserID: 1, Programme: dvr.Programme{ChannelID: channels[0].ID, Start: now.Add(4 * time.Second), End: now.Add(time.Hour)}}
	if err := st.InsertJob(ctx, &j); err != nil {
		t.Fatal(err)
	}
	viewer := &core.User{ID: 2, Username: "viewer", StreamLimit: 1}
	caps := core.ClientCaps{ClientID: "tv", Platform: "Fixture"}
	l := sessionLive{service: s, app: a}
	all := nodes
	for _, mode := range []string{"solo", "no-card", "no-port", "failed-port"} {
		nodes = all
		nodes[1].Caps.HardwareEncoderWorking = mode != "no-card"
		if mode == "solo" {
			nodes = nodes[:1]
		}
		if mode == "failed-port" {
			for i := range nodes {
				nodes[i].ProtocolVersion = 1
				nodes[i].InternalAddress = "https://127.0.0.1:1"
			}
			a.deployment.guard = &nodewire.Guard{}
			a.deployment.protocol.Store(1)
			a.deployment.workerPorts.Failed(nodes[1].ID, nodes[1].Incarnation, nodes[1].InternalAddress)
		}
		a.noteMembers(nodes, time.Now(), true)
		target := a.recordingTarget(ctx, j.Programme.ChannelID, livetv.PreferRecorderCard)
		id, err := l.Tune(ctx, viewer, channels[1].ID, caps, "session")
		if err != nil || !s.Running(id) || target != "" || livetv.SessionRoute(id) != "" {
			t.Errorf("%s target=%q tune=%v route=%q", mode, target, err, livetv.SessionRoute(id))
		}
		if err == nil {
			if e := l.Stop(ctx, viewer, id); e != nil {
				t.Fatal(e)
			}
		}
	}
}
