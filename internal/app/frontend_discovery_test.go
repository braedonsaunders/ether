package app

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

type probeFixture struct{ probe, response string }

func (p probeFixture) RespondDiscovery(_ context.Context, r frontend.DiscoveryRequest) ([]byte, bool) {
	if !strings.EqualFold(string(r.Data), p.probe) {
		return nil, false
	}
	return []byte(p.response + " " + r.Endpoint), true
}

type blockingProbe struct {
	entered chan struct{}
	release chan struct{}
}

func (p blockingProbe) RespondDiscovery(context.Context, frontend.DiscoveryRequest) ([]byte, bool) {
	close(p.entered)
	<-p.release
	return []byte("late"), true
}

func TestDisabledSurfaceCannotReplyToInflightProbe(t *testing.T) {
	d := newSharedDiscovery(context.Background())
	d.listen = func() (net.PacketConn, error) { return net.ListenPacket("udp4", "127.0.0.1:0") }
	p := blockingProbe{entered: make(chan struct{}), release: make(chan struct{})}
	endpoint := func(context.Context, frontend.Protocol, netip.AddrPort) (string, error) { return "http://example", nil }
	if err := d.add("jellyfin", discoveryEntry{p, endpoint}); err != nil {
		t.Fatal(err)
	}
	defer d.close()
	d.mu.Lock()
	addr := d.conn.LocalAddr().String()
	d.mu.Unlock()
	client, err := net.Dial("udp4", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if _, err = client.Write([]byte("probe")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.entered:
	case <-time.After(time.Second):
		t.Fatal("probe not delivered")
	}
	d.remove("jellyfin")
	close(p.release)
	_ = client.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	buf := make([]byte, 32)
	if n, err := client.Read(buf); err == nil {
		t.Fatalf("disabled surface replied: %q", buf[:n])
	}
}

type discoveryFrontend struct {
	id    frontend.Protocol
	probe string
}

func (f discoveryFrontend) Describe() frontend.Descriptor {
	return frontend.Descriptor{ID: f.id, Name: string(f.id)}
}
func (f discoveryFrontend) Mount(context.Context, frontend.Host) (frontend.Instance, error) {
	return discoveryInstance{f}, nil
}

type discoveryInstance struct{ discoveryFrontend }

func (i discoveryInstance) Handler() http.Handler { return http.NotFoundHandler() }
func (i discoveryInstance) Listeners() []frontend.ListenerSpec {
	return []frontend.ListenerSpec{{Shared: true, PathPrefix: "/" + string(i.id)}}
}
func (discoveryInstance) Discovery() []frontend.Announcer        { return nil }
func (discoveryInstance) Status(context.Context) frontend.Status { return frontend.Status{} }
func (discoveryInstance) Close(context.Context) error            { return nil }
func (i discoveryInstance) RespondDiscovery(_ context.Context, req frontend.DiscoveryRequest) ([]byte, bool) {
	if string(req.Data) != i.probe {
		return nil, false
	}
	return []byte(i.id), true
}

// discoveryReply asks addr like an app: again each second, as datagrams get lost,
// until patience is over. "" is no answer. Each call has a socket of its own, so
// that a late answer to an earlier question is none to this one.
func discoveryReply(t *testing.T, addr, message string, patience time.Duration) string {
	t.Helper()
	conn, err := net.Dial("udp4", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	buf := make([]byte, 4096)
	for deadline := time.Now().Add(patience); time.Now().Before(deadline); {
		if _, err := conn.Write([]byte(message)); err != nil {
			t.Fatal(err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(min(patience, time.Second)))
		if n, err := conn.Read(buf); err == nil {
			return string(buf[:n])
		}
	}
	return ""
}

const (
	discoveryAnswers = time.Minute            // for an answer that must come
	discoverySilence = 200 * time.Millisecond // for one that must not
)

func TestDiscoveryFollowsFrontendMountLifecycle(t *testing.T) {
	registry := frontend.NewRegistry(func(frontend.Protocol) frontend.Host { return frontend.Host{} })
	for _, f := range []discoveryFrontend{{"jellyfin", "jelly"}, {"emby", "emby"}} {
		if err := registry.Register(f); err != nil {
			t.Fatal(err)
		}
	}
	m := newFrontendListeners(registry)
	m.discovery = newSharedDiscovery(context.Background())
	m.discovery.listen = func() (net.PacketConn, error) { return net.ListenPacket("udp4", "127.0.0.1:0") }
	m.discoveryEndpoint = func(context.Context, frontend.Protocol, netip.AddrPort) (string, error) { return "http://example", nil }
	defer m.close(context.Background())
	for _, id := range []frontend.Protocol{"jellyfin", "emby"} {
		if err := m.start(context.Background(), id); err != nil {
			t.Fatal(err)
		}
	}
	m.discovery.mu.Lock()
	addr := m.discovery.conn.LocalAddr().String()
	m.discovery.mu.Unlock()
	if got := discoveryReply(t, addr, "jelly", discoveryAnswers); got != "jellyfin" {
		t.Fatalf("jelly response %q", got)
	}
	if err := m.stop(context.Background(), "jellyfin"); err != nil {
		t.Fatal(err)
	}
	if got := discoveryReply(t, addr, "jelly", discoverySilence); got != "" {
		t.Fatalf("disabled surface announced: %q", got)
	}
	if got := discoveryReply(t, addr, "emby", discoveryAnswers); got != "emby" {
		t.Fatalf("emby response %q", got)
	}
	if err := m.stop(context.Background(), "emby"); err != nil {
		t.Fatal(err)
	}
	m.discovery.mu.Lock()
	conn := m.discovery.conn
	m.discovery.mu.Unlock()
	if conn != nil {
		t.Fatal("last unmount left socket open")
	}
}

func TestSharedDiscoveryMultiplexesAndUnbinds(t *testing.T) {
	d := newSharedDiscovery(context.Background())
	var binds atomic.Int32
	d.listen = func() (net.PacketConn, error) { binds.Add(1); return net.ListenPacket("udp4", "127.0.0.1:0") }
	endpoint := func(_ context.Context, id frontend.Protocol, _ netip.AddrPort) (string, error) {
		return "http://example/" + string(id), nil
	}
	if err := d.add("jellyfin", discoveryEntry{probeFixture{"who jelly", "jelly"}, endpoint}); err != nil {
		t.Fatal(err)
	}
	if err := d.add("emby", discoveryEntry{probeFixture{"who emby", "emby"}, endpoint}); err != nil {
		t.Fatal(err)
	}
	defer d.close()
	if binds.Load() != 1 {
		t.Fatal("multiple sockets", binds.Load())
	}
	d.mu.Lock()
	addr := d.conn.LocalAddr().String()
	d.mu.Unlock()
	probe := func(message string, want string) {
		t.Helper()
		patience := discoveryAnswers
		if want == "" {
			patience = discoverySilence
		}
		if got := discoveryReply(t, addr, message, patience); got != want {
			t.Fatalf("probe %q got %q, want %q", message, got, want)
		}
	}
	probe("WHO JELLY", "jelly http://example/jellyfin")
	probe("who emby", "emby http://example/emby")
	d.remove("jellyfin")
	probe("who jelly", "")
	probe("who emby", "emby http://example/emby")
	d.remove("emby")
	d.mu.Lock()
	conn := d.conn
	d.mu.Unlock()
	if conn != nil {
		t.Fatal("socket stayed bound")
	}
	if err := d.add("jellyfin", discoveryEntry{probeFixture{"who jelly", "jelly"}, endpoint}); err != nil || binds.Load() != 2 {
		t.Fatalf("rebind: %v %d", err, binds.Load())
	}
}

func TestSharedDiscoveryBindFailureRetries(t *testing.T) {
	d := newSharedDiscovery(context.Background())
	defer d.close()
	var attempts int
	d.listen = func() (net.PacketConn, error) {
		attempts++
		if attempts == 1 {
			return nil, errors.New("busy")
		}
		return net.ListenPacket("udp4", "127.0.0.1:0")
	}
	endpoint := func(context.Context, frontend.Protocol, netip.AddrPort) (string, error) { return "http://example", nil }
	if err := d.add("jellyfin", discoveryEntry{probeFixture{}, endpoint}); err == nil || d.error() == nil {
		t.Fatal("bind failure hidden")
	}
	if err := d.add("emby", discoveryEntry{probeFixture{}, endpoint}); err != nil || d.error() != nil {
		t.Fatalf("retry failed: %v", err)
	}
}
