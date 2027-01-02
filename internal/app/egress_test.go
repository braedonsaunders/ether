package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/egress"
)

func egressNode(id, ip string, live bool) cluster.Node {
	return cluster.Node{ID: id, Name: id, Live: live, Caps: cluster.Caps{EgressIP: ip, EgressDirectIP: ip}}
}

func TestEgressWarning(t *testing.T) {
	if w := egressWarning([]cluster.Node{egressNode("a", "203.0.113.1", true), egressNode("b", "203.0.113.1", true), egressNode("c", "", true)}); w != "" {
		t.Fatalf("same address warned: %s", w)
	}
	if w := egressWarning([]cluster.Node{egressNode("a", "203.0.113.1", true), egressNode("dead", "198.51.100.9", false)}); w != "" {
		t.Fatalf("dead node counted: %s", w)
	}
	w := egressWarning([]cluster.Node{egressNode("b", "198.51.100.2", true), egressNode("a", "203.0.113.1", true), egressNode("c", "203.0.113.1", true)})
	want := "nodes use different public addresses for debrid (198.51.100.2: b; 203.0.113.1: a, c); a debrid account can be limited when it is used from more than one address"
	if w != want {
		t.Fatalf("warning %q", w)
	}
}

func TestEgressWarningUsesEffectiveDebridRoute(t *testing.T) {
	nodes := []cluster.Node{
		{ID: "proxied", Name: "proxied", Live: true, Caps: cluster.Caps{EgressDirectIP: "203.0.113.1", EgressRoutes: map[string]string{"debrid": "198.51.100.2"}}},
		{ID: "default", Name: "default", Live: true, Caps: cluster.Caps{EgressDirectIP: "203.0.113.1", EgressRoutes: map[string]string{"indexers": "198.51.100.3", "livetv": "192.0.2.55"}}},
	}
	if w := egressWarning(nodes); w == "" || !strings.Contains(w, "198.51.100.2: proxied; 203.0.113.1: default") {
		t.Fatalf("different effective Debrid addresses not warned: %q", w)
	}
	nodes[0].Caps.EgressRoutes["debrid"] = "203.0.113.1"
	if w := egressWarning(nodes); w != "" {
		t.Fatalf("unrelated route difference warned: %q", w)
	}
	nodes[0].Caps.EgressRoutes["debrid"] = ""
	if w := egressWarning(nodes); w != "" {
		t.Fatalf("failed debrid route fell back to direct IP or warned: %q", w)
	}
	legacy := []cluster.Node{
		{ID: "old-a", Name: "old-a", Live: true, Caps: cluster.Caps{EgressIP: "203.0.113.1"}},
		{ID: "old-b", Name: "old-b", Live: true, Caps: cluster.Caps{EgressIP: "198.51.100.2"}},
	}
	if w := egressWarning(legacy); w != "" {
		t.Fatalf("legacy unclassified addresses treated as Debrid: %q", w)
	}
	liveTVOnly := []cluster.Node{
		{ID: "main", Name: "main", Live: true, Caps: cluster.Caps{EgressDirectIP: "203.0.113.1"}},
		{ID: "tv", Name: "tv", Live: true, Caps: cluster.Caps{Roles: config.NodeRoles{config.RoleLiveTV}, EgressDirectIP: "45.38.16.202"}},
	}
	if w := egressWarning(liveTVOnly); w != "" {
		t.Fatalf("Live TV-only node triggered Debrid warning: %q", w)
	}
	serverOnly := []cluster.Node{
		{ID: "main", Name: "main", Live: true, Caps: cluster.Caps{EgressDirectIP: "203.0.113.1"}},
		{ID: "srv", Name: "srv", Live: true, Caps: cluster.Caps{Roles: config.NodeRoles{config.RoleServer}, EgressDirectIP: "198.51.100.44"}},
	}
	if w := egressWarning(serverOnly); w != "" {
		t.Fatalf("server-only node triggered Debrid warning: %q", w)
	}
}

func TestProbeEgressAddressesUsesSingleProxyProbe(t *testing.T) {
	record := func(policy egress.Policy, proxyIP string) (string, map[string]string, []egress.Capability) {
		var mu sync.Mutex
		var calls []egress.Capability
		direct, routes := probeEgressAddresses(context.Background(), policy, func(_ context.Context, cap egress.Capability) string {
			mu.Lock()
			calls = append(calls, cap)
			mu.Unlock()
			if cap == egress.CapDirect {
				return "203.0.113.1"
			}
			return proxyIP
		})
		return direct, routes, calls
	}

	direct, routes, calls := record(egress.Policy{Enabled: true, Indexers: true, LiveTV: true, Debrid: true}, "198.51.100.20")
	if len(calls) != 2 {
		t.Fatalf("expected 2 probes (direct + single proxy), got %d: %v", len(calls), calls)
	}
	directCalls, proxyCalls := 0, 0
	for _, c := range calls {
		if c == egress.CapDirect {
			directCalls++
		} else {
			proxyCalls++
		}
	}
	if directCalls != 1 || proxyCalls != 1 {
		t.Fatalf("expected 1 direct and 1 proxy probe, got %v", calls)
	}
	if direct != "203.0.113.1" {
		t.Fatalf("direct IP = %q, want 203.0.113.1", direct)
	}
	for _, name := range []string{"indexers", "livetv", "debrid"} {
		if routes[name] != "198.51.100.20" {
			t.Fatalf("routes[%q] = %q, want 198.51.100.20", name, routes[name])
		}
	}

	direct, routes, calls = record(egress.Policy{Enabled: true, Indexers: true, Debrid: true}, "")
	if len(calls) != 2 || direct != "203.0.113.1" || len(routes) != 2 {
		t.Fatalf("failed proxy probe unexpected result: calls=%v direct=%q routes=%#v", calls, direct, routes)
	}
	for _, name := range []string{"indexers", "debrid"} {
		v, ok := routes[name]
		if !ok || v != "" {
			t.Fatalf("failed proxy probe routes[%q] = (%q, %v), want (\"\", true)", name, v, ok)
		}
	}

	for _, tc := range []struct {
		name   string
		policy egress.Policy
	}{
		{name: "disabled", policy: egress.Policy{Enabled: false, Debrid: true}},
		{name: "enabled without routes", policy: egress.Policy{Enabled: true}},
	} {
		direct, routes, calls = record(tc.policy, "198.51.100.20")
		if len(calls) != 1 || calls[0] != egress.CapDirect {
			t.Fatalf("%s: expected 1 direct probe, got %v", tc.name, calls)
		}
		if direct != "203.0.113.1" || routes == nil || len(routes) != 0 {
			t.Fatalf("%s: unexpected result direct=%q routes=%#v", tc.name, direct, routes)
		}
	}
}

func TestEgressProbeRoutesOnlyIncludesEnabledServices(t *testing.T) {
	liveOnly := egressProbeRoutes(egress.Policy{Enabled: true, LiveTV: true})
	if len(liveOnly) != 1 || liveOnly[0].name != "livetv" {
		t.Fatalf("Live TV-only route probes = %#v", liveOnly)
	}
	multi := egressProbeRoutes(egress.Policy{Enabled: true, Metadata: true, Extras: true, PlexTV: true})
	if len(multi) != 3 || multi[0].name != "metadata" || multi[1].name != "extras" || multi[2].name != "plextv" {
		t.Fatalf("multi-route probes = %#v", multi)
	}
	disabled := egressProbeRoutes(egress.Policy{Enabled: false, Indexers: true, Stremio: true, LiveTV: true, Debrid: true, Usenet: true, Metadata: true, Extras: true, PlexTV: true})
	if len(disabled) != 0 {
		t.Fatalf("disabled routes reported as active: %#v", disabled)
	}
}

func TestClusterStatusReportsEgressWarning(t *testing.T) {
	fm := &fakeMembers{Solo: cluster.NewSolo(cluster.Local{Identity: cluster.Identity{NodeID: "a", Name: "a"}}, nil)}
	fm.nodes = []cluster.Node{egressNode("a", "203.0.113.1", true), egressNode("b", "198.51.100.2", true)}
	a := &App{cluster: fm, log: quietLog()}
	w := httptest.NewRecorder()
	a.clusterHandler().ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	var st clusterStatus
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Warnings) != 1 || !strings.Contains(st.Warnings[0], "different public addresses") {
		t.Fatalf("warnings %v", st.Warnings)
	}
}

func TestLeaderLogsEgressWarningOncePerChange(t *testing.T) {
	var buf bytes.Buffer
	a := &App{cluster: cluster.NewSolo(cluster.Local{Identity: cluster.Identity{NodeID: "a"}}, nil), log: slog.New(slog.NewTextHandler(&buf, nil))}
	split := []cluster.Node{egressNode("a", "203.0.113.1", true), egressNode("b", "198.51.100.2", true)}
	last := ""
	a.noteEgress(split, &last)
	a.noteEgress(split, &last)
	if n := strings.Count(buf.String(), "different public addresses"); n != 1 {
		t.Fatalf("logged %d times:\n%s", n, buf.String())
	}
	a.noteEgress(split[:1], &last)
	if !strings.Contains(buf.String(), "one public address") {
		t.Fatalf("recovery not logged:\n%s", buf.String())
	}
}

type fakeWAN struct {
	ip    string
	calls int
}

func (f *fakeWAN) Detect(context.Context) (net.IP, error) {
	f.calls++
	if f.ip == "" {
		return nil, errors.New("offline")
	}
	return net.ParseIP(f.ip), nil
}

func TestDetectEgressUsesSourcePath(t *testing.T) {
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := &App{cfg: cfg, log: quietLog()}
	wan := &fakeWAN{ip: "203.0.113.7"}
	if ip := a.detectEgress(context.Background(), wan); ip != "203.0.113.7" || wan.calls != 1 {
		t.Fatalf("source lookup %q (%d calls)", ip, wan.calls)
	}
	wan.ip = ""
	if ip := a.detectEgress(context.Background(), wan); ip != "" {
		t.Fatalf("failed lookup returned %q", ip)
	}
	a.egress = &egressIP{}
	a.egress.updatePolicyKey("policy-a")
	routes := map[string]string{"livetv": "198.51.100.20"}
	gen := a.egress.generation()
	if !a.egress.setSnapshot(gen, legacyEgressIP("203.0.113.7", routes), "203.0.113.7", routes) {
		t.Fatal("fresh snapshot rejected")
	}
	got := a.nodeCaps()
	if got.EgressIP != "198.51.100.20" || got.EgressDirectIP != "203.0.113.7" {
		t.Fatalf("unexpected legacy/direct egress addresses: %#v", got)
	}
	if got.EgressRoutes["livetv"] != "198.51.100.20" {
		t.Fatalf("livetv route IP = %q", got.EgressRoutes["livetv"])
	}
	if a.egress.updatePolicyKey("policy-a") {
		t.Fatal("unchanged policy invalidated egress snapshot")
	}
	if got := a.nodeCaps(); got.EgressDirectIP != "203.0.113.7" {
		t.Fatalf("unchanged policy cleared egress snapshot: %#v", got)
	}
	if !a.egress.updatePolicyKey("policy-b") {
		t.Fatal("changed policy did not invalidate egress snapshot")
	}
	if got := a.nodeCaps(); got.EgressIP != "" || got.EgressDirectIP != "" || got.EgressRoutes != nil {
		t.Fatalf("invalidated egress snapshot retained stale values: %#v", got)
	}
	if a.egress.setSnapshot(gen, "198.51.100.20", "203.0.113.7", routes) {
		t.Fatal("stale generation snapshot was accepted")
	}
	if outboundEgressKey(config.Outbound{Enabled: false, URL: "http://a:8080", Debrid: true}) !=
		outboundEgressKey(config.Outbound{Enabled: false, URL: "http://b:9090", LiveTV: true}) {
		t.Fatal("disabled outbound policy key changed for inactive fields")
	}
}
