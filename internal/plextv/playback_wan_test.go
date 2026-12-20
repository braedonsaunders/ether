package plextv

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/remote"
)

type routedTestWAN struct {
	fakeWAN
	direct bool
}

func (w *routedTestWAN) DetectWithDirectRoute(ctx context.Context) (net.IP, bool, error) {
	ip, err := w.Detect(ctx)
	return ip, w.direct, err
}

func TestPlaybackWANUsesFreshObservationsOnly(t *testing.T) {
	t.Setenv("ETHER_PUBLIC_URL", "")
	cfg := testConfig()
	cfg.Plex.RemoteAccess = true
	now := time.Unix(1_800_000_000, 0)
	wan := &routedTestWAN{fakeWAN: fakeWAN{ip: "203.0.113.54"}, direct: true}
	mapper := &fakeMapper{}
	r, err := NewRegistrar(RegistrarOptions{
		Config: &memConfig{cfg: cfg}, WAN: wan, Mapper: mapper,
		Now: func() time.Time { return now },
		LAN: func() ([]net.IP, error) { return nil, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	expect := func(want netip.Addr) {
		t.Helper()
		if got := r.PlaybackWAN(cfg); got != want {
			t.Fatalf("PlaybackWAN = %v, want %v", got, want)
		}
	}
	var unknown netip.Addr
	expect(unknown)
	r.refreshAddresses(t.Context(), cfg)
	expect(netip.MustParseAddr(wan.ip))
	now = now.Add(2 * r.o.AddressInterval)
	expect(unknown)

	r.refreshAddresses(t.Context(), cfg)
	wan.ip = ""
	r.refreshAddresses(t.Context(), cfg)
	expect(unknown)
	if r.Status().PublicIP == "" {
		t.Fatal("failed observation should still retain the last published address")
	}

	wan.ip, wan.direct = "203.0.113.54", false
	r.refreshAddresses(t.Context(), cfg)
	expect(unknown)

	wan.ip, wan.direct = "100.64.3.7", true
	r.refreshAddresses(t.Context(), cfg)
	expect(unknown)

	mapper.st = remote.MappingStatus{Active: true, ExternalIP: "203.0.113.55", UpdatedAt: now}
	r.refreshAddresses(t.Context(), cfg)
	expect(netip.MustParseAddr(mapper.st.ExternalIP))
	now = now.Add(2 * r.o.AddressInterval)
	r.refreshAddresses(t.Context(), cfg)
	expect(unknown)

	cfg.Plex.PublicHost = "203.0.113.56"
	r.refreshAddresses(t.Context(), cfg)
	expect(unknown)
}
