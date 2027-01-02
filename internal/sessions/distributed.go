package sessions

import (
	"context"
	"errors"
	"net/http"

	"github.com/braedonsaunders/ether/internal/core"
)

// DistributedHLS preserves broker authentication and stable public URLs. The
// implementation must retain uncertain starts and fence all replacements.
type DistributedHLS interface {
	Supports(core.HLSRequest) bool
	Allocated(string) bool
	StartDistributedHLS(context.Context, int64, string, string, core.HLSRequest) (core.HLSSession, error)
	Session(string) (core.HLSSession, bool)
	Stop(string)
}

// PlexExecutionOwner distinguishes the local input feeding a conversion
// from another broker's decision under the same public ID.
type PlexExecutionOwner interface {
	OwnsPlexExecution(id, playID string) bool
}

// FullDistributedHLS collects the optional capabilities the broker uses.
// Keep both the runtime and its automatic wrapper checked against this set
// when adding a capability. Smaller backends can still implement a subset.
type FullDistributedHLS interface {
	DistributedHLS
	distributedLocalFallback
	neutralBindingStore
	neutralControl
	versionEncoderRetirer
	PlexExecutionOwner
	UnsupportedReason(core.HLSRequest) string
	CheckDistributedHLSSource(int64, string, string, core.HLSRequest) error
	EncoderRetirement(string) (core.EncoderRetirement, bool)
	DistributedEnded(string) bool
	BindDelivery(func(http.ResponseWriter, *http.Request, string)) error
	BindLocalClientSession(context.Context, string, *core.PlaySession) error
	BindMediaBrowserDelivery(http.Handler) error
	BindPlexDelivery(http.Handler) error
	ForwardMedia(http.ResponseWriter, *http.Request, string, string) bool
	ForwardEncodedMedia(http.ResponseWriter, *http.Request, string) bool
	ForwardGrantMedia(http.ResponseWriter, *http.Request, string) bool
	SavePlexBinding(context.Context, string, []byte) error
	LoadPlexBinding(context.Context, string) ([]byte, error)
	DeleteBinding(context.Context, string) error
	NeutralMediaCurrent(context.Context, string) bool
}

// distributedLocalFallback is optionally implemented by DistributedHLS backends
// that support handing a failed start back to a full-server's local transcoder
// while asynchronously retiring any post-reserve remote placement fence.
type distributedLocalFallback interface {
	AbandonForLocalFallback(id string)
	OwnsPublicSession(id string) bool
}

// canFallbackLocally reports whether this broker has a local transcoder able
// to start HLS sessions (full-server node), excluding nil and specialist
// decision-only stubs such as clusterplayback's DecisionTranscoder.
func (b *Broker) canFallbackLocally() bool {
	if b == nil || b.deps.Transcoder == nil {
		return false
	}
	if cap, ok := b.deps.Transcoder.(interface{ CanTranscodeLocally() bool }); ok {
		return cap.CanTranscodeLocally()
	}
	return true
}

func ownsDistributed(remote DistributedHLS, id string) bool {
	if remote == nil {
		return false
	}
	if fb, ok := remote.(distributedLocalFallback); ok {
		return fb.OwnsPublicSession(id)
	}
	return remote.Allocated(id)
}

// Keep the local transcoder's optional interfaces visible to existing code.
func (b *Broker) transcodeSession(id string) (core.HLSSession, bool) {
	if d := b.deps.DistributedHLS; ownsDistributed(d, id) {
		return d.Session(id)
	}
	if b.deps.Transcoder == nil {
		return nil, false
	}
	return b.deps.Transcoder.Session(id)
}
func (b *Broker) transcodeStop(id string) {
	if d := b.deps.DistributedHLS; ownsDistributed(d, id) {
		d.Stop(id)
	}
	if b.deps.Transcoder != nil {
		b.deps.Transcoder.Stop(id)
	}
}

// localConversionReason explains why q, which a clustered node could hand to
// a remote encoder, stays on the local one. It returns "" when q is offered
// remotely or there is no remote encoder path to explain.
func localConversionReason(remote DistributedHLS, q core.HLSRequest, rungsStayLocal bool) string {
	switch {
	case remote == nil:
		return ""
	case rungsStayLocal && q.QualityRungs:
		return "adaptive quality ladder"
	case rungsStayLocal && q.Protocol == core.ProtocolHTTP:
		return "continuous stream"
	}
	if explainer, ok := remote.(interface{ UnsupportedReason(core.HLSRequest) string }); ok {
		return explainer.UnsupportedReason(q)
	}
	if remote.Supports(q) {
		return ""
	}
	return "not supported by remote encoders"
}

// logRemoteRefusal records why a conversion that was offered to another server
// runs on this one. That this server is the best placed is no warning.
func (b *Broker) logRemoteRefusal(id string, err error) {
	switch {
	case b.deps.Logger == nil:
	case errors.Is(err, core.ErrConvertedHere):
		b.deps.Logger.Info("video conversion kept on this node", "session", id, "reason", core.ErrConvertedHere)
	default:
		b.deps.Logger.Warn("remote transcode start failed; falling back to local transcoder", "session", id, "err", err)
	}
}

// logLocalConversion records why a video conversion runs on this node when
// the cluster could have placed it on another node's encoder.
func (b *Broker) logLocalConversion(id string, remote DistributedHLS, q core.HLSRequest, rungsStayLocal bool) {
	if b.deps.Logger == nil || q.Decision.Kind != core.DecisionTranscode || !q.Decision.EncodesVideo(q.Info) {
		return
	}
	if reason := localConversionReason(remote, q, rungsStayLocal); reason != "" {
		b.deps.Logger.Info("video conversion kept on this node", "session", id, "reason", reason)
	}
}
