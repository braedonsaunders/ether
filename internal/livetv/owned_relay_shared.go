package livetv

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type relayOutputKey struct {
	channel, decision string
	video, audio      string
	audioShaping      string
	height, bitrate   int
	copyOnly, hdr, dv bool
	copyFirst         bool
	keepAudio         bool // a backup can need a different audio encoder for this output
	web               bool // see webPlayer: what a web page gets, no TV shares
	cut               time.Duration
	viewer            int64  // personal channels are private to a viewer
	audience          string // viewers who may not see the same backups don't share
	aacChannels       int    // the most channels its player takes in AAC, 0 for no limit
}

// aacChannelLimit is the viewer's limit below 5.1. The first viewer's limit
// decides what a source that changes later is converted to for everybody.
func aacChannelLimit(caps core.ClientCaps) int {
	n := 0
	for _, limit := range caps.AudioLimits {
		if (limit.Codec == "aac" || limit.Codec == "*") && limit.Name == "audio.channels" && limit.Type == "upperBound" && limit.Value < 6 && (n == 0 || limit.Value < n) {
			n = limit.Value
		}
	}
	return n
}

type sharedRelay struct {
	ready    chan struct{}
	stopping chan struct{}
	refs     int
	p        *relayProducer
	stop     func()
}

func outputKey(ss *session, caps core.ClientCaps, dec core.Decision, cut time.Duration) relayOutputKey {
	decision := dec
	decision.Reason = ""
	encoded, _ := json.Marshal(decision)
	ss.mu.Lock()
	key := relayOutputKey{
		channel: ss.info.Channel.ID, decision: string(encoded), cut: cut, copyFirst: ss.copyFirst, web: webPlayer(caps),
		audioShaping: strings.Join(liveAudioFilters(caps, 2), ","),
		keepAudio:    dec.Container == transcode.ContainerMPEGTS && plexOnAppleTV(caps),
		video:        strings.Join(caps.VideoCodecs, ","), audio: strings.Join(caps.AudioCodecs, ","),
		height: caps.MaxHeight, bitrate: caps.MaxBitrateKbps, audience: ss.info.Channel.audience,
		copyOnly: caps.NoVideoTranscode, hdr: caps.HDR10, dv: caps.DolbyVision,
		aacChannels: aacChannelLimit(caps),
	}
	if ss.info.Channel.Personal != nil {
		key.viewer = ss.info.UserID
	}
	ss.mu.Unlock()
	return key
}

// The producer keeps its original session even when its first viewer leaves.
// A new viewer must accept its future audio choices, not just today's track.
func acceptsRelayAudio(running, viewer core.ClientCaps, out core.MediaInfo) bool {
	if viewer.ConvertSurroundAudio && !running.ConvertSurroundAudio ||
		viewer.TranscodeAACMaxChannels > 0 && (running.TranscodeAACMaxChannels == 0 || viewer.TranscodeAACMaxChannels < running.TranscodeAACMaxChannels) {
		return false
	}
	for _, limit := range viewer.AudioLimits {
		if !slices.Contains(running.AudioLimits, limit) {
			return false
		}
	}
	for _, list := range [][]string{running.AudioCodecs, running.TranscodeAudioCodecs} {
		for _, codec := range list {
			if !viewer.SupportsAudio(codec) || !transcode.SegmentedAudioCopyOK(viewer, codec) {
				return false
			}
		}
	}
	for _, a := range out.Streams {
		if a.Type == "audio" {
			return a.Codec != "" && a.Channels > 0 && !transcode.AudioNeedsConversion(a, viewer)
		}
	}
	return false
}

// A recovering output can outlive its input grant. Use its probe only
// for the same source and only if this viewer would share that output.
func (s *Service) joinRecoveringRelay(ss *session, src StreamSource, headers http.Header) bool {
	if ss.owned != nil || ss.ephemeral || ss.caps.LiveRecoveryEncode || ss.info.Channel.Kind != "iptv" || (src.resolvedPolicy != nil && src.resolvedPolicy.pluginID != "") || src.streamOpenURL != "" {
		return false
	}
	state := &s.direct
	state.mu.Lock()
	var matches []*sharedRelay
	for key, sh := range state.relays {
		if key.channel == ss.info.Channel.ID && sh.p != nil && sh.stopping == nil {
			matches = append(matches, sh)
		}
	}
	state.mu.Unlock()
	for _, sh := range matches {
		p := sh.p
		p.tl.mu.Lock()
		recovering := !p.tl.closed && p.tl.err == nil && len(p.tl.window) > 0 && (p.tl.inputFailed || p.tl.slating > 0)
		p.tl.mu.Unlock()
		if !recovering {
			continue
		}
		owner := p.sess.Load()
		owner.mu.Lock()
		same := owner.inputSource.ID == src.ID && providerSourceID(owner.info.Channel, owner.inputSource) == providerSourceID(ss.info.Channel, src) &&
			(owner.inputSource.resolvedPolicy == nil || owner.inputSource.resolvedPolicy.pluginID == "") && owner.inputSource.streamOpenURL == "" &&
			owner.inputURL == src.URL && reflect.DeepEqual(owner.inputHeaders, headers)
		owner.mu.Unlock()
		if !same {
			continue
		}
		p.mu.Lock()
		info, copying := p.info, p.dec.VideoCopy
		p.mu.Unlock()
		if !copying {
			continue
		}
		probe := &session{info: ss.info, caps: ss.caps, inputSource: src, copyFirst: ss.copyFirst, steadyRefused: ss.steadyRefused}
		dec, cut, steady := s.relayPlan(probe, info)
		if steady || !dec.VideoCopy {
			continue
		}
		caps := relayCaps(ss.caps)
		key := outputKey(ss, caps, dec, cut)
		out := liveRelayInfo(info, dec)
		if !slices.Equal(p.caps.AudioCodecs, caps.AudioCodecs) {
			if !acceptsRelayAudio(p.caps, caps, out) {
				continue
			}
			// Look up and later release the original lease. All other fields
			// still have to match, including the decision and audio filters.
			key.audio = strings.Join(p.caps.AudioCodecs, ",")
		}
		// The producer keeps its own video capabilities on every replan.
		// An extra ability on the joining player cannot change that output.
		if !p.caps.DolbyVision {
			key.dv = false
		}
		if key.aacChannels == 0 {
			key.aacChannels = aacChannelLimit(p.caps) // fewer channels suit it too
		}
		// Planning can overlap a recovery or its last viewer leaving.
		p.tl.mu.Lock()
		state.mu.Lock()
		joined := state.relays[key] == sh && sh.stopping == nil && p.sess.Load() == owner &&
			!p.tl.closed && p.tl.err == nil && (p.tl.inputFailed || p.tl.slating > 0)
		if joined {
			sh.refs++
		}
		state.mu.Unlock()
		p.tl.mu.Unlock()
		if !joined {
			continue
		}
		if leavesStillPlaylist(caps) {
			p.tl.leavesStill.Store(true)
		}
		ss.inputSource, ss.inputURL, ss.inputHeaders = src, src.URL, headers.Clone()
		ss.owned = s.sharedRelayLease(key, sh)
		ss.info.MediaInfo, ss.relayInfo, ss.info.ActiveSourceID = &info, &out, src.ID
		return true
	}
	return false
}

// acquireOwnedRelay shares the selected output without sharing viewer state.
// Its input grant and encoder lifetime belong to the output, so any viewer
// can leave first without interrupting the remaining viewers.
func (s *Service) acquireOwnedRelay(ctx context.Context, ss *session, info core.MediaInfo, caps core.ClientCaps, dec core.Decision, cut time.Duration) (*ownedLease, error) {
	key := outputKey(ss, caps, dec, cut)

	state := &s.direct
	for {
		state.mu.Lock()
		if err := ctx.Err(); err != nil {
			state.mu.Unlock()
			return nil, err
		}
		sh := state.relays[key]
		if sh == nil {
			sh = &sharedRelay{ready: make(chan struct{})}
			if state.relays == nil {
				state.relays = make(map[relayOutputKey]*sharedRelay)
			}
			state.relays[key] = sh
			state.mu.Unlock()

			p, stop, err := func() (p *relayProducer, stop func(), err error) {
				defer func() {
					if recover() != nil {
						err = core.ErrNotAvailable
					}
				}()
				return s.openSharedRelay(ctx, ss, info, caps, dec, cut)
			}()
			state.mu.Lock()
			if err != nil {
				delete(state.relays, key)
			} else {
				sh.p, sh.stop, sh.refs = p, stop, 1
			}
			close(sh.ready)
			state.mu.Unlock()
			if err != nil {
				return nil, err
			}
			go s.runSharedRelay(p.sess.Load().ctx, key, sh)
			return s.sharedRelayLease(key, sh), nil
		}
		if sh.p != nil && sh.stopping == nil {
			sh.refs++
			if leavesStillPlaylist(caps) {
				sh.p.tl.leavesStill.Store(true)
			}
			state.mu.Unlock()
			s.revokeInput(ss) // discard the joiner's probe grant
			return s.sharedRelayLease(key, sh), nil
		}
		ready := sh.ready
		if sh.stopping != nil {
			ready = sh.stopping
		}
		state.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ready:
		}
	}
}

func (s *Service) openSharedRelay(ctx context.Context, viewer *session, info core.MediaInfo, caps core.ClientCaps, dec core.Decision, cut time.Duration) (*relayProducer, func(), error) {
	lifetime, cancel := context.WithCancel(s.serviceContext())
	viewer.mu.Lock()
	if viewer.closed || viewer.ctx != nil && viewer.ctx.Err() != nil {
		viewer.mu.Unlock()
		cancel()
		return nil, nil, core.ErrNotFound
	}
	input := &session{
		info: viewer.info, caps: viewer.caps, user: viewer.user, ctx: lifetime,
		inputSource: viewer.inputSource, inputURL: viewer.inputURL, inputHeaders: viewer.inputHeaders,
		sniffedManifest: viewer.sniffedManifest, steadyRefused: viewer.steadyRefused, copyFirst: viewer.copyFirst,
	}
	replaced := s.transferInput(viewer, input)
	viewer.mu.Unlock()
	s.inputRelay.releaseGrant(replaced)
	started := false
	defer func() {
		if !started {
			cancel()
			s.revokeInput(input)
		}
	}()
	p := s.newRelayProducer(input, info, caps, dec, cut)
	p.shared = true
	if err := p.start(ctx, info, dec, cut, false, true); err != nil {
		cancel()
		viewer.mu.Lock()
		var replaced *inputGrant
		if !viewer.closed && (viewer.ctx == nil || viewer.ctx.Err() == nil) {
			replaced = s.transferInput(input, viewer)
		}
		viewer.mu.Unlock()
		s.inputRelay.releaseGrant(replaced)
		s.revokeInput(input)
		return nil, nil, err
	}
	s.enableOwnedTimeshift(p.tl, input.info.Channel)
	p.tl.stopRecovery = cancel
	if p.tl.guardOutputDeadline || dec.VideoCopy {
		p.tl.warmSlate()
	}
	go p.tl.run(lifetime)
	stop := func() {
		cancel()
		defer s.revokeInput(input)
		p.close()
	}
	started = true
	return p, stop, nil
}

func (s *Service) runSharedRelay(ctx context.Context, key relayOutputKey, sh *sharedRelay) {
	defer func() {
		panicked := recover() != nil
		state := &s.direct
		state.mu.Lock()
		stop := sh.stopping == nil
		if stop {
			sh.stopping = make(chan struct{})
		}
		state.mu.Unlock()
		if stop {
			defer s.stopSharedRelay(key, sh)
		}
		if panicked {
			sh.p.tl.fail(core.ErrNotAvailable)
		}
	}()
	sh.p.run(ctx)
}

func (s *Service) stopSharedRelay(key relayOutputKey, sh *sharedRelay) {
	defer func() {
		state := &s.direct
		state.mu.Lock()
		delete(state.relays, key)
		close(sh.stopping)
		state.mu.Unlock()
	}()
	sh.stop()
}

func (s *Service) sharedRelayLease(key relayOutputKey, sh *sharedRelay) *ownedLease {
	return &ownedLease{tl: sh.p.tl, relay: sh.p, sharedRelay: sh, provider: sh.p.servingProvider, release: func() {
		state := &s.direct
		state.mu.Lock()
		sh.refs--
		stop := sh.refs == 0 && sh.stopping == nil
		if stop && sh.stopping == nil {
			sh.stopping = make(chan struct{})
		}
		state.mu.Unlock()
		if stop {
			s.stopSharedRelay(key, sh)
		}
	}}
}

// publishOwnedLocked updates the viewer's lease and the input readers' view
// together. The grant itself stays owned by the producer.
func (ss *session) publishOwnedLocked(lease *ownedLease) {
	ss.owned = lease
	var owner *session
	if lease != nil && lease.relay != nil && lease.relay.shared {
		owner = lease.relay.sess.Load()
	}
	ss.sharedInput.Store(owner)
}
