package app

import (
	"context"
	"io"
	"net"
	"net/http/httptrace"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv"
)

// One unreachable card can appear twice, first as a potential line holder,
// then as an available encoder. Count actual connections, independent of time.
func TestLiveCardDoesNotRetryADeadPort(t *testing.T) {
	t.Setenv(config.AcceptRemoteTranscodesEnv, "")
	base := setupTestAppConfigured(t, true, Options{}, func(c *config.Config) { c.Server.InternalAddress = "https://127.0.0.1" })
	local, card := cardMember(t, "one", false), cardMember(t, "two", true)
	card.Caps.LiveTVSessions = 1
	card.Caps.LiveTVInputs = []string{livetv.ViewerRoute("channel", "channel")}
	members := func() []cluster.Node {
		local.LastSeen, card.LastSeen = time.Now(), time.Now()
		return []cluster.Node{local, card}
	}
	a := cardServer(t, base, local.ID, members)
	ca, key := privateIssuerFiles(t, t.TempDir())
	a.deployment = &deploymentRuntime{settings: clusterconfig.Deployment{CAFile: ca, CAKeyFile: key, RootsFile: ca, InternalAddress: local.InternalAddress}}
	if err := a.buildPrivateCredentials(); err != nil {
		t.Fatal(err)
	}
	a.deployment.autoManaged = true
	a.deployment.protocol.Store(1)

	var attempts atomic.Int32
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
		ConnectStart: func(_, _ string) { attempts.Add(1) },
	})
	press := func(ctx context.Context) {
		t.Helper()
		_, _, err, handled := a.routeLiveTune(ctx, &core.User{ID: 2}, "channel", nil, core.ClientCaps{}, "device")
		if handled || err != nil {
			t.Fatalf("no local fallback, handled=%v err=%v", handled, err)
		}
	}
	press(ctx)
	if attempts.Load() != 0 {
		t.Fatal("unprobed worker contacted")
	}
	a.deployment.workerPorts.Probed(card.ID, card.Incarnation, card.InternalAddress, time.Now(), true)
	press(ctx)
	if n := attempts.Load(); n != 1 {
		t.Errorf("first press made %d connections, want 1", n)
	}
	press(ctx)
	if n := attempts.Load(); n != 1 {
		t.Errorf("two presses made %d connections, want 1 total", n)
	}

	// The socket accepts TCP but drops everything including the TLS hello.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	card.InternalAddress = "https://" + ln.Addr().String()
	a.deployment.workerPorts.Probed(card.ID, card.Incarnation, card.InternalAddress, time.Now(), true)
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err == nil {
			defer conn.Close()
			io.Copy(io.Discard, conn)
		}
	}()
	press(ctx)
	ln.Close()
	<-done
	press(ctx)
	if attempts.Load() != 2 || a.livePortReady(card) {
		t.Fatalf("dropped traffic attempted %d times", attempts.Load()-1)
	}
}
