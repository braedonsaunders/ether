package app

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
)

func (a *App) recordingPeersEnabled() bool {
	return a != nil && a.privateProtocol() != 0 && a.deployment.getGuard() != nil && a.autoLiveRelay()
}

// The writer ID survives restarts. A parallel check by ID also finds older
// recordings and volumes that moved to another server. Never send a path.
func (a *App) recordingPeer(ctx context.Context, rec dvr.Recording, remove bool) (cluster.Node, error) {
	lookup, done := context.WithTimeout(ctx, time.Second)
	nodes, err := a.cluster.AllNodes(lookup)
	done()
	if err != nil {
		return cluster.Node{}, err
	}
	writer, name := rec.Writer, ""
	var holder cluster.Node
	for _, n := range nodes {
		if n.ID == rec.Writer {
			holder = n
			name = strings.TrimSpace(n.Name)
			break
		}
	}
	// A sleeping disk can take several seconds to answer the first read.
	// Search elsewhere only for legacy or moved files.
	direct := holder.ID != "" && holder.ID != a.clusterNodeID()
	if direct {
		if !liveRelayMember(holder) {
			return cluster.Node{}, &core.RecordingNodeOfflineError{Node: name, ID: writer}
		}
		// The writer rechecks the root and file before unlinking.
		if remove {
			return holder, nil
		}
		spin, cancel := context.WithTimeout(ctx, 10*time.Second)
		status := a.checkRecording(spin, holder, rec.ID, false)
		cancel()
		switch status {
		case http.StatusOK:
			return holder, nil
		case http.StatusNotFound: // look for a moved volume below
		default:
			return cluster.Node{}, &core.RecordingNodeOfflineError{Node: name, ID: writer}
		}
	}
	read, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	type result struct {
		node   cluster.Node
		status int
	}
	answers := make(chan result, len(nodes))
	waiting := 0

	for _, n := range nodes {
		if direct && n.ID == holder.ID {
			continue
		}
		if n.ID == a.clusterNodeID() || !n.Caps.Roles.FullServer() {
			continue
		}
		if !liveRelayMember(n) {
			if writer == "" {
				writer, name = n.ID, strings.TrimSpace(n.Name)
			}
			continue
		}
		waiting++
		go func() {
			answers <- result{n, a.checkRecording(read, n, rec.ID, remove)}
		}()
	}
	for range waiting {
		answer := <-answers
		switch answer.status {
		case http.StatusOK:
			return answer.node, nil
		case http.StatusNotFound:
			continue
		default:
			if writer == "" {
				writer, name = answer.node.ID, strings.TrimSpace(answer.node.Name)
			}
		}
	}
	if writer != "" {
		return cluster.Node{}, &core.RecordingNodeOfflineError{Node: name, ID: writer}
	}
	return cluster.Node{}, core.ErrSourceUnavailable
}

func (a *App) checkRecording(ctx context.Context, n cluster.Node, id string, remove bool) int {
	endpoint, tr, err := a.privateTransport(ctx, a.deployment.getGuard(), n, false)
	if err != nil {
		return 0
	}
	defer tr.CloseIdleConnections()
	endpoint.Path = liveTVWorkerPath + "recording/" + id
	if remove {
		endpoint.RawQuery = "presence=1"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, endpoint.String(), nil)
	if err != nil {
		return 0
	}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		return 0
	}
	resp.Body.Close()
	return resp.StatusCode
}

func (a *App) removeRemoteRecording(ctx context.Context, rec dvr.Recording, owner bool, policy *dvr.RetentionPolicy) error {
	if !a.recordingPeersEnabled() || a.liveDVRLibrary == nil {
		return core.ErrNotAvailable
	}
	peer, err := a.recordingPeer(ctx, rec, true)
	if err != nil {
		return err
	}
	_, err = sendLiveTVWorker[bool](ctx, a, "remove-recording", liveTVWorkRequest{target: &peer, ID: rec.ID, OwnerRemoval: owner, Retention: policy})
	return err
}
