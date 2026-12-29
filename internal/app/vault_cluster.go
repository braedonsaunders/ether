package app

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/nodewire"
	"github.com/braedonsaunders/ether/internal/nodewire/outbound"
	"github.com/braedonsaunders/ether/internal/vault"
)

const vaultFrameLimit = 64 << 20

func (a *App) clusterVault(ctx context.Context, local vault.Store, shared bool) vault.Store {
	r, ok := local.(vault.ReplicaStore)
	if !ok || a.cluster == nil {
		return local
	}
	a.vaultCompact = r.Compact
	node := a.clusterNode()
	if node == nil {
		return local
	}
	var peer vault.FramePeer
	if !shared && a.deployment != nil && !a.deployment.autoManaged {
		peer = a.vaultExchange
		mux := http.NewServeMux()
		mux.HandleFunc("GET /private/vault/{key}", func(w http.ResponseWriter, req *http.Request) {
			frame, err := r.ReadFrame(req.Context(), vault.Key(req.PathValue("key")))
			if err != nil {
				http.NotFound(w, req)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(frame)
		})
		mux.HandleFunc("PUT /private/vault/{key}", func(w http.ResponseWriter, req *http.Request) {
			frame, err := io.ReadAll(http.MaxBytesReader(w, req.Body, vaultFrameLimit))
			if err != nil || r.InstallFrame(req.Context(), vault.Key(req.PathValue("key")), frame) != nil {
				w.WriteHeader(400)
				return
			}
			w.WriteHeader(204)
		})
		a.deployment.vaultHandler = mux
	}
	wrapped, closeCluster := vault.WithCluster(ctx, r, node, peer, a.log.With("component", "vault-cluster"))
	a.closers = append(a.closers, closeCluster)
	return wrapped
}

// vaultPeerAnswer is how long another server has for the first word of its answer to a
// question for a file: a Play waits for it.
const vaultPeerAnswer = 2 * time.Second

func (a *App) vaultExchange(ctx context.Context, id string, key vault.Key, frame []byte) ([]byte, error) {
	guard := a.deployment.getGuard()
	if guard == nil {
		return nil, errors.New("private guard unavailable")
	}
	nodes, err := a.cluster.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	for _, n := range nodes {
		if n.ID != id || !n.Live || n.Draining {
			continue
		}
		identity := nodewire.Identity{Cluster: a.cfg.Read().Server.MachineIdentifier, NodeID: id, Boot: n.Incarnation}
		endpoint, err := a.privateEndpoint(ctx, identity)
		if err != nil {
			return nil, err
		}
		u, err := url.Parse(endpoint)
		if err != nil {
			return nil, err
		}
		tc, err := guard.ClientTLS(identity, u.Hostname())
		if err != nil {
			return nil, err
		}
		tr, err := outbound.New(endpoint, tc, 3*time.Second, func(ctx context.Context, s tls.ConnectionState) error {
			return guard.RecheckServer(ctx, s, identity, u.Hostname())
		})
		if err != nil {
			return nil, err
		}
		defer tr.CloseIdleConnections()
		method := "GET"
		if frame != nil {
			method = "PUT"
		}
		asked, end := context.WithCancelCause(ctx)
		defer end(nil)
		req, err := http.NewRequestWithContext(asked, method, strings.TrimRight(endpoint, "/")+"/private/vault/"+url.PathEscape(string(key)), bytes.NewReader(frame))
		if err != nil {
			return nil, err
		}
		patience := time.AfterFunc(vaultPeerAnswer, func() {
			if frame == nil { // a file that is handed over takes its time
				end(vault.ErrPeerSilent)
			}
		})
		res, err := tr.RoundTrip(req)
		patience.Stop()
		if err != nil {
			if cause := context.Cause(asked); errors.Is(cause, vault.ErrPeerSilent) {
				return nil, cause
			}
			return nil, err
		}
		defer res.Body.Close()
		if frame != nil && res.StatusCode == 204 {
			return nil, nil
		}
		if frame != nil || res.StatusCode != 200 {
			return nil, vault.ErrPayloadMissing
		}
		b, err := io.ReadAll(io.LimitReader(res.Body, vaultFrameLimit+1))
		if len(b) > vaultFrameLimit {
			return nil, errors.New("vault frame too large")
		}
		return b, err
	}
	return nil, vault.ErrPayloadMissing
}
