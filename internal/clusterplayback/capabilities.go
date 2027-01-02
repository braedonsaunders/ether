package clusterplayback

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nodewire"
	"github.com/braedonsaunders/ether/internal/nodewire/outbound"
	"github.com/braedonsaunders/ether/internal/remotetranscode"
	"github.com/braedonsaunders/ether/internal/transcode"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

const CapabilitiesPath = "/cluster/playback/capabilities"

type capabilityReply struct {
	Identity     nodewire.Identity
	Capabilities remotetranscode.Capabilities
	Supported    bool
	Refusal      string `json:",omitempty"` // what keeps the request off this server
	// HardwareEncoder is request-specific, from the real backend plan/probe.
	HardwareEncoder string `json:",omitempty"`
	// Converting is how many videos the server converts right now. A server
	// from before this field sends nothing.
	Converting *int `json:",omitempty"`
}

// No process or provider work is allowed in this trusted backend preflight.
type requestSupport interface{ SupportsDistributedRequest(core.HLSRequest) bool }

func (r *Runtime) supportsBackend(q core.HLSRequest) bool {
	if r.o.Encoder == nil || !remotetranscode.SupportsRequest(q, r.o.WorkerCapabilities) {
		return false
	}
	backend, ok := r.o.Encoder.(requestSupport)
	return ok && backend.SupportsDistributedRequest(q)
}
func (r *Runtime) capabilitiesHTTP(w http.ResponseWriter, q *http.Request) {
	peer, e := r.o.Guard.Request(q)
	if e != nil || r.o.MemberRole(q.Context(), peer, config.RoleServer) != nil {
		http.Error(w, "denied", 401)
		return
	}
	if q.Method != "POST" {
		http.Error(w, "method", 405)
		return
	}
	var wire capabilityRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, q.Body, remotetranscode.MaxMessage))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&wire) != nil || decoder.Decode(new(any)) != io.EOF {
		http.Error(w, "unsupported", 422)
		return
	}
	request := wire.Request
	request.Info.Keyframes = wire.Keyframes
	if !validPreparedKeyframes(request.Info) || request.InputURL != "" || !remotetranscode.SupportsRequest(request, r.o.WorkerCapabilities) {
		http.Error(w, "unsupported", 422)
		return
	}
	supported := r.o.Eligible(q.Context(), r.o.Self, config.RoleTranscode) == nil && r.supportsBackend(request)
	reply := capabilityReply{Identity: r.o.Self, Capabilities: r.o.WorkerCapabilities, Supported: supported}
	if backend, ok := r.o.Encoder.(interface{ DistributedRefusal(core.HLSRequest) string }); !supported && ok {
		reply.Refusal = backend.DistributedRefusal(request)
	}
	if backend, ok := r.o.Encoder.(interface{ DistributedHardwareEncoder(core.HLSRequest) string }); supported && ok {
		reply.HardwareEncoder = backend.DistributedHardwareEncoder(request)
	}
	if backend, ok := r.o.Encoder.(interface {
		DistributedConverting(session, play string) int
	}); ok {
		// A server does not count the play it is asked about: its own earlier
		// encoder would send the film away at every seek.
		n := backend.DistributedConverting(request.SessionID, "")
		reply.Converting = &n
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(reply)
}

// workerAnswer is what a server says about one conversion.
type workerAnswer struct {
	caps       remotetranscode.Capabilities
	hardware   string
	converting int // -1 when the server does not say
}

func (r *Runtime) workerCapabilities(ctx context.Context, id nodewire.Identity, q core.HLSRequest) (remotetranscode.Capabilities, string, error) {
	answer, err := r.askWorker(ctx, id, q, true)
	return answer.caps, answer.hardware, err
}

// askWorker asks a server whether it can convert q. A busy server can miss the
// short time it has, so a caller that needs the answer is patient: a server that
// answered too late is asked once more. One that can convert the film itself is
// not, since a person is waiting for the film.
func (r *Runtime) askWorker(ctx context.Context, id nodewire.Identity, q core.HLSRequest, patient bool) (workerAnswer, error) {
	var none workerAnswer
	q.InputURL = ""
	ep, tc, check, e := r.peer(ctx, id, CapabilitiesPath)
	if e != nil {
		return none, unanswered("its address is not known")
	}
	dial, answer := 5*time.Second, 5*time.Second
	ports := r.o.WorkerPorts
	address := strings.TrimSuffix(ep, CapabilitiesPath)
	if ports != nil {
		if !ports.Ready(id.NodeID, id.Boot, address) {
			return none, unanswered("its private port has not answered a check")
		}
		dial, answer = time.Second, 2*time.Second
	}
	if !patient {
		dial, answer = 500*time.Millisecond, time.Second
	}
	transport, e := outbound.New(ep, tc, dial, check)
	if e != nil {
		return none, unanswered("the connection failed")
	}
	defer transport.CloseIdleConnections()
	sent := transcode.ForAnotherNode(q)
	// The answer doesn't turn on them, and an older server would refuse them.
	sent.Info.KeyframeTimes = nil
	raw, e := json.Marshal(capabilityRequest{Request: sent, Keyframes: sent.Info.Keyframes})
	if e != nil || len(raw) > remotetranscode.MaxMessage {
		return none, unanswered("the film is described at too great a length")
	}
	client := &http.Client{Transport: transport, Timeout: answer, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	post := func() (int, []byte, error) {
		request, err := http.NewRequestWithContext(ctx, "POST", ep, bytes.NewReader(raw))
		if err != nil {
			return 0, nil, err
		}
		request.Header.Set("Content-Type", "application/json")
		response, err := client.Do(request)
		if err != nil {
			return 0, nil, err
		}
		defer response.Body.Close()
		body, err := io.ReadAll(io.LimitReader(response.Body, remotetranscode.MaxMessage+1))
		if err == nil && len(body) > remotetranscode.MaxMessage {
			err = errors.New("oversized answer")
		}
		return response.StatusCode, body, err
	}
	status, body, e := post()
	timedOut := func(err error) bool {
		var late net.Error
		return errors.As(err, &late) && late.Timeout()
	}
	if patient && timedOut(e) && ctx.Err() == nil {
		status, body, e = post()
	}
	if e != nil {
		// Missing the short limit alone does not set a server aside: the port
		// checks judge it, and the next caller may have to wait for it.
		if ports != nil && ctx.Err() == nil && (patient || !timedOut(e)) {
			ports.Failed(id.NodeID, id.Boot, address)
		}
		switch {
		case timedOut(e) && patient:
			return none, unanswered("no answer in time, asked twice")
		case timedOut(e):
			return none, unanswered("no answer in time")
		}
		return none, unanswered("the connection failed")
	}
	if status == http.StatusUnprocessableEntity {
		return none, unsupported("its server refuses the request")
	}
	if status != http.StatusOK {
		return none, unanswered("it refused to answer")
	}
	var reply capabilityReply
	if json.Unmarshal(body, &reply) != nil || reply.Identity != id {
		return none, unanswered("its answer could not be read")
	}
	caps, e := remotetranscode.NormalizeCapabilities(reply.Capabilities)
	if e != nil || len(reply.HardwareEncoder) > 64 {
		return none, unanswered("its answer could not be read")
	}
	if reason := remotetranscode.UnsupportedReason(q, caps); reason != "" {
		return none, unsupported(reason)
	}
	if !reply.Supported {
		return none, unsupported(cmp.Or(strings.ToValidUTF8(reply.Refusal[:min(len(reply.Refusal), 80)], ""), "its server can't convert this film"))
	}
	converting := -1
	if reply.Converting != nil && *reply.Converting >= 0 {
		converting = *reply.Converting
	}
	return workerAnswer{caps: intersectCapabilities(caps, r.o.RemoteCapabilities), hardware: reply.HardwareEncoder, converting: converting}, nil
}
func intersectCapabilities(a, b remotetranscode.Capabilities) remotetranscode.Capabilities {
	return remotetranscode.Capabilities{CopyTimeline: a.CopyTimeline && b.CopyTimeline, AuthoredRamp: a.AuthoredRamp && b.AuthoredRamp, HLS: a.HLS && b.HLS, SegmentSeek: a.SegmentSeek && b.SegmentSeek, DASH: a.DASH && b.DASH, HTTP: a.HTTP && b.HTTP, ABR: a.ABR && b.ABR, SoftSubtitles: a.SoftSubtitles && b.SoftSubtitles, Controls: a.Controls && b.Controls, Keyframes: a.Keyframes && b.Keyframes, MuxedSubtitles: a.MuxedSubtitles && b.MuxedSubtitles, BurnSubtitles: a.BurnSubtitles && b.BurnSubtitles, TextRenditions: a.TextRenditions && b.TextRenditions, KeyframeTimes: a.KeyframeTimes && b.KeyframeTimes, Observations: a.Observations && b.Observations, RecoveryStart: a.RecoveryStart && b.RecoveryStart}
}
