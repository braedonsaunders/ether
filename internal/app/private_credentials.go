package app

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/nodewire"
	"github.com/braedonsaunders/ether/internal/startup"
)

// issuePrivateSnapshot reopens projected Secret files on every rotation. The
// issuer is an explicit trusted deployment key, independent of encryption keys.
func issuePrivateSnapshot(d clusterconfig.Deployment, self nodewire.Identity) (*nodewire.Snapshot, error) {
	ca, err := clusterconfig.ReadSecretFile(d.CAFile, 16384)
	if err != nil {
		return nil, err
	}
	key, err := clusterconfig.ReadSecretFile(d.CAKeyFile, 8192)
	if err != nil {
		return nil, err
	}
	roots, err := clusterconfig.ReadSecretFile(d.RootsFile, 131072)
	if err != nil {
		return nil, err
	}
	cb, _ := pem.Decode(ca)
	kb, _ := pem.Decode(key)
	if cb == nil || cb.Type != "CERTIFICATE" || kb == nil || kb.Type != "PRIVATE KEY" {
		return nil, nodewire.ErrInvalid
	}
	parsed, err := x509.ParsePKCS8PrivateKey(kb.Bytes)
	if err != nil {
		return nil, nodewire.ErrInvalid
	}
	signer, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return nil, nodewire.ErrInvalid
	}
	origin, err := url.Parse(d.InternalAddress)
	if err != nil {
		return nil, nodewire.ErrInvalid
	}
	return issueLeafWithCA(cb.Bytes, signer, roots, self, []string{origin.Hostname()}, time.Duration(d.ClockSkewMillis)*time.Millisecond)
}

func issueLeafWithCA(caDER []byte, caKey ed25519.PrivateKey, rootsPEM []byte, self nodewire.Identity, hosts []string, clockSkew time.Duration) (*nodewire.Snapshot, error) {
	_, leafKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, nodewire.ErrInvalid
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, leafKey)
	if err != nil {
		return nil, nodewire.ErrInvalid
	}
	now := time.Now()
	leaf, err := nodewire.Issue(caDER, caKey, csr, self, hosts, now, 12*time.Hour, clockSkew)
	if err != nil {
		return nil, err
	}
	leafDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	if err != nil {
		return nil, nodewire.ErrInvalid
	}
	return nodewire.NewSnapshot(self, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: leafDER}), rootsPEM, now)
}

// keptMembers are the live members of the cluster as they were at read.
type keptMembers struct {
	nodes []cluster.Node
	read  time.Time
}

// noteMembers keeps the live members. During the time in which silence says nothing
// (refreshMembers) those of before stay with them, unless they have started again.
func (a *App) noteMembers(nodes []cluster.Node, read time.Time, silenceCounts bool) {
	var before []cluster.Node
	if kept := a.members.Load(); kept != nil && !silenceCounts {
		before = kept.nodes
	}
	live := []cluster.Node{}
	for _, n := range nodes {
		if n.Live {
			live = append(live, n)
		} else if i := slices.IndexFunc(before, func(b cluster.Node) bool { return b.ID == n.ID && b.Incarnation == n.Incarnation }); i >= 0 {
			live = append(live, before[i])
		}
	}
	a.members.Store(&keptMembers{nodes: live, read: read})
}

type runningLiveTV struct{}

// forRunningLiveTV marks a question about another node that a piece of a running
// channel waits for.
func forRunningLiveTV(ctx context.Context) context.Context {
	return context.WithValue(ctx, runningLiveTV{}, true)
}

// privateRequest says which node asks (nodewire.Guard.Request).
func privateRequest(guard *nodewire.Guard, r *http.Request) (*http.Request, nodewire.Identity, error) {
	if strings.HasPrefix(r.URL.Path, liveTVWorkerPath+"media/") || r.URL.Path == liveTVWorkerPath+"control/running" || r.URL.Path == startup.PlacesPath {
		r = r.WithContext(forRunningLiveTV(r.Context()))
	}
	peer, err := guard.Request(r)
	return r, peer, err
}

// membersForLiveTV are the members a running channel may go on with: those of the last
// read (refreshMembers), seconds ago, or in an outage for as long as the channel may go
// on itself. Like the viewer's permission it is a yes from before, which only the
// database could have taken back.
func (a *App) membersForLiveTV(ctx context.Context) keptMembers {
	kept := a.members.Load()
	if kept == nil || ctx.Value(runningLiveTV{}) == nil && !nodewire.Connecting(ctx) ||
		time.Since(kept.read) >= livetv.LoginPlaceFor && !a.databaseAwayForAll() {
		return keptMembers{}
	}
	return *kept
}

// privateMember queries current DB authority; no cached success survives a lost
// heartbeat, changed boot, removal or unknown role. Without an answer the last
// read stands. Only the pieces
// of a running channel and new connections, whose requests come here again, make do with
// what was read last (membersForLiveTV).
func (a *App) privateMember(ctx context.Context, id nodewire.Identity) (cluster.Node, error) {
	deny := func(reason string) (cluster.Node, error) {
		return cluster.Node{}, fmt.Errorf("%w: membership %s", nodewire.ErrDenied, reason)
	}
	if id.Cluster != a.cfg.Get().Server.MachineIdentifier {
		return deny("cluster_mismatch")
	}
	if kept := a.membersForLiveTV(ctx); kept.nodes != nil {
		if n, reason := a.memberIn(kept.nodes, id, true); reason == "" {
			return n, nil
		}
	}
	// While the database gives no answer nobody is taken out: a member of the
	// last read stays one.
	last := a.lastMembers.Load()
	stays := func() (cluster.Node, bool) {
		if last == nil {
			return cluster.Node{}, false
		}
		n, reason := a.memberIn(*last, id, true)
		return n, reason == ""
	}
	if a.dbAvail.Down() {
		if n, ok := stays(); ok {
			return n, nil
		}
	}
	wait := 3 * time.Second
	if last != nil {
		wait = time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	nodes, err := a.cluster.AllNodes(ctx)
	if err != nil {
		if n, ok := stays(); ok {
			return n, nil
		}
		return deny("query_unavailable")
	}
	// Nobody's heartbeat says anything until the database has been heard from
	// for a while after a silence (refreshMembers).
	counts := time.Since(a.dbAvail.HeardFrom()) >= clusterLiveAfter
	n, reason := a.memberIn(nodes, id, false)
	if !counts && (reason == "not_live" || strings.HasPrefix(reason, "heartbeat_")) {
		if before, ok := stays(); ok && before.Incarnation == id.Boot {
			return before, nil
		}
	}
	if counts {
		a.lastMembers.Store(&nodes)
	}
	if reason != "" {
		return deny(reason)
	}
	return n, nil
}

// memberIn finds the node among those just read, or among kept ones, which were live
// then. Otherwise it says why it is no member.
func (a *App) memberIn(nodes []cluster.Node, id nodewire.Identity, kept bool) (cluster.Node, string) {
	deny := func(reason string) (cluster.Node, string) { return cluster.Node{}, reason }
	bound := time.Duration(0)
	if a.deployment != nil {
		bound = time.Duration(a.deployment.settings.ClockSkewMillis) * time.Millisecond
	}
	for _, n := range nodes {
		if n.ID != id.NodeID {
			continue
		}
		if n.Incarnation != id.Boot {
			return deny("boot_mismatch")
		}
		if age := n.LastSeenAge(time.Now()); !kept && age < -bound {
			return deny(fmt.Sprintf("heartbeat_future age=%s bound=%s", age, bound))
		} else if !kept && age >= clusterLiveAfter {
			return deny(fmt.Sprintf("heartbeat_stale age=%s", age))
		}
		if !n.Live {
			return deny("not_live")
		}
		if n.Caps.Roles.Validate() != nil {
			return deny("invalid_roles")
		}
		return n, ""
	}
	return deny("node_missing")
}

func (a *App) privateEndpoint(ctx context.Context, id nodewire.Identity) (string, error) {
	n, err := a.privateMember(ctx, id)
	if err != nil {
		return "", err
	}
	if n.InternalAddress == "" {
		return "", errors.New("private endpoint unavailable")
	}
	return n.InternalAddress, nil
}
