package sessions

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"github.com/braedonsaunders/ether/internal/clusterplayback/playstate"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// ForwardSession answers r by the server that holds session id, for an app whose
// balancer has sent it to this one. It reports false without an error when the
// session is nobody's, this server's own, that of a server that no longer runs, or
// not one of the frontend that was asked: the caller then says that it does not
// exist. An error means that its server runs and does not answer now.
func (b *Broker) ForwardSession(w http.ResponseWriter, r *http.Request, id string, asked frontend.Protocol) (bool, error) {
	// A request goes from one server to another once and no further.
	if b.cluster == nil || b.deps.ForwardSession == nil || r.Header.Get(core.DeliveryHopHeader) != "" || !b.maybeSessionID(id, asked) {
		return false, nil
	}
	b.mu.Lock()
	s := b.sessions[id]
	// A Plex app's start can take over what its decision has opened on another
	// server, and that one learns of it a little later. Only the database knows.
	here := s != nil && !b.policy(s.public.Protocol).ExternalAdmission
	var record playstate.PlayRecord
	if here {
		record = s.playRecord
	}
	b.mu.Unlock()
	if here && (record.Epoch == 0 || b.deps.Plays.Readable(r.Context(), record)) {
		return false, nil
	}
	if plays := b.deps.Plays; plays != nil {
		for _, kind := range []string{string(asked), "live"} {
			p, err := plays.Lookup(r.Context(), kind, id)
			if err == nil {
				return plays.RouteRecord(r.Context(), p, func(node string) error {
					return b.deps.ForwardSession(w, r, node, id, asked)
				})
			}
			if !errors.Is(err, core.ErrNotFound) {
				return false, err
			}
			if known, e := plays.Known(r.Context(), kind, id); e != nil || known {
				return false, e
			}
		}
	}
	node, protocol, err := b.cluster.store.owner(r.Context(), id)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (protocol != asked || node == b.cluster.node.NodeID()) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	err = b.deps.ForwardSession(w, r, node, id, protocol)
	if errors.Is(err, core.ErrNoSessionPeer) {
		b.noPeer.Do(func() {
			if b.deps.Logger != nil {
				b.deps.Logger.Warn("an app asked this server for a playback that another server of the cluster holds, and the servers have no private connection to hand it on. The balancer has to keep an app on one server", "protocol", protocol)
			}
		})
		return false, nil
	}
	if errors.Is(err, core.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// maybeSessionID tells the IDs that Ether gives out from anything else, so that a
// caller who tries some costs no look in the database. A Plex app names its own.
func (b *Broker) maybeSessionID(id string, protocol frontend.Protocol) bool {
	if b.policy(protocol).ExternalAdmission {
		return validPlexTranscodeID(id)
	}
	length := 26 // as sessionID makes them
	switch protocol {
	case "":
		return false
	case "silo":
		length = 36
	case "jellyfin", "emby":
		length = 32
	}
	if len(id) != length {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

// owner is the server that opened session id, and the protocol of its app.
func (c clusterStore) owner(ctx context.Context, id string) (string, frontend.Protocol, error) {
	var node string
	var protocol frontend.Protocol
	err := c.db.QueryRowContext(ctx, `SELECT node_id,protocol FROM plex_sessions WHERE id=? AND surface IS NOT NULL AND protocol IS NOT NULL`, id).Scan(&node, &protocol)
	return node, protocol, err
}

// A broker media handler can be reached without an adapter owner hop
// (notably a MediaBrowser segment). Route before any attempted restore.
func (b *Broker) routePiece(w http.ResponseWriter, r *http.Request, id string, protocol frontend.Protocol) bool {
	if b.deps.Plays == nil {
		return false
	}
	handled, err := b.ForwardSession(w, r, id, protocol)
	if err != nil {
		frontend.SetSessionServerGone(w)
		http.Error(w, core.ErrSessionOwnerGone.Error(), http.StatusServiceUnavailable)
		return true
	}
	return handled
}
