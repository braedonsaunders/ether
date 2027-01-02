package core

import "cmp"

// RecordingNodeOfflineMessage is the viewer wording for a recording stored on
// a cluster node that is offline. {node} is the node's name.
const RecordingNodeOfflineMessage = "This recording is on {node}, which is offline. It plays again when {node} is back."

// RecordingNodeUnknownMessage is the same for a server whose name is gone.
const RecordingNodeUnknownMessage = "This recording is on a server that is offline. It plays again when that server is back."

// RecordingNodeOfflineError reports a DVR recording kept on another cluster
// node's own disk while that node is offline. It is a source-unavailable
// error, so existing checks keep working.
type RecordingNodeOfflineError struct {
	Node string // its display name, "" once a stopped server has left the cluster
	ID   string
}

func (e *RecordingNodeOfflineError) Error() string {
	return "recording is on cluster node " + cmp.Or(e.Node, e.ID) + ", which is offline"
}

func (e *RecordingNodeOfflineError) Unwrap() error { return ErrSourceUnavailable }
