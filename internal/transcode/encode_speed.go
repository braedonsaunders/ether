package transcode

import (
	"math"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/hoststat"
	"github.com/braedonsaunders/ether/internal/lru"
)

const (
	speedSampleWindow     = 2 * time.Second
	speedSampleTTL        = 3 * time.Minute
	slowEncodeSpeed       = 0.95
	ladderAdmissionSpeed  = 1.3
	ladderWithdrawalSpeed = 1.1
)

type ladderSpeedSample struct {
	admission             float64
	estimate              float64
	beforeLiveStep        float64
	liveDevice, liveCodec string
	liveDecode            bool
}

// A sample belongs to a specific encoding workload and the load observed while
// producing it. An idle device or an SDR encode cannot qualify a busy HDR run.
type encodeSpeedKey struct {
	device, encoder, inputCodec, inputFormat      string
	inputWidth, inputHeight, width, height        int
	fps, outputFPS, inputDepth, cpuLoad, otherGPU int
	inputRange, toneRoute                         string
	tenBit, toneMap, burn, hardwareDecode         bool
}

type encodeSpeedSampler struct {
	key                      encodeSpeedKey
	baseline                 Progress
	slow                     int
	belowRealtime            int
	ladderSlow               int
	checkedAt                time.Time
	live                     LiveEncodeSpeed
	given                    time.Duration
	offered, made, window    time.Duration
	first                    time.Time
	delivered, suppliedUntil time.Time
	continuous               bool
}

// LiveEncodeSpeed belongs to one running encoder. A slow output alone
// cannot tell a late input from a machine that cannot keep up.
type LiveEncodeSpeed struct {
	since time.Time
	slow  int
}

// LiveStepHelped requires a clear speed gain before another size cut.
// A zero baseline means this is the first cut.
func LiveStepHelped(before, now float64) bool { return now >= 1.1*before || 1-now <= (1-before)/2 }

// LowerHeight asks for a smaller picture only after three consecutive
// windows of encoder pressure. Choose the nearest rung whose pixel count
// fits the measured throughput. Nothing is remembered about the device.
func (l *LiveEncodeSpeed) LowerHeight(now time.Time, height int, speed float64, pressure bool) int {
	if !pressure || !(speed > 0 && speed < 1) {
		*l = LiveEncodeSpeed{}
		return 0
	}
	if l.since.IsZero() || now.Sub(l.since) > 3*speedSampleWindow {
		*l = LiveEncodeSpeed{since: now}
		return 0
	}
	if now.Sub(l.since) < speedSampleWindow {
		return 0
	}
	l.since = now
	l.slow++
	if l.slow < 3 {
		return 0
	}
	*l = LiveEncodeSpeed{}
	next := nextEncodeHeight(height)
	for next > 0 && float64(next*next) > speed*float64(height*height) && nextEncodeHeight(next) > 0 {
		next = nextEncodeHeight(next)
	}
	return next
}

func (m *Manager) encodeSpeedKey(spec runSpec, cmd Command, held *hardwareReservation) encodeSpeedKey {
	video := spec.Info.Video()
	if video == nil {
		return encodeSpeedKey{}
	}
	encoder, _ := spec.videoEncoder()
	pic := spec.hardwareLoad()
	device, _, _ := hardwareCommand(cmd)
	key := encodeSpeedKey{
		device: device, encoder: encoder, inputCodec: video.Codec, inputFormat: video.PixelFormat,
		inputWidth: video.Width, inputHeight: video.Height, width: pic.width, height: pic.height,
		fps: int(math.Round(video.FrameRate * 10)), tenBit: pic.tenBit,
		outputFPS: int(math.Round(spec.Decision.H264FrameRate * 10)), inputDepth: video.BitDepth,
		inputRange: encodedRange(video), toneRoute: encodeToneRoute(spec, cmd.Args),
		toneMap: spec.Decision.ToneMap, burn: spec.Decision.BurnSubtitles, hardwareDecode: hasHardwareDecode(cmd.Args),
	}
	if spec.LiveInput {
		return key
	}
	if runner, ok := m.runner.(hardwareRunner); ok && device != "" {
		cmd.hardwareReservation = held
		key.otherGPU = runner.gate.otherLoad(device, cmd)
	}
	if m.opts.cpuLoad != nil {
		// Round CPU load into bands so normal jitter does not invalidate samples.
		key.cpuLoad = int(m.opts.cpuLoad() / 25)
	}
	return key
}

func encodeToneRoute(spec runSpec, args []string) string {
	if !spec.Decision.ToneMap {
		return ""
	}
	graph := filterGraph(args)
	if hardwareToneGraph(videoPlan{graph: graph, inputArgs: args}) {
		return "gpu"
	}
	switch {
	case strings.Contains(graph, "scale_vaapi="):
		return "cpu-with-vaapi-scale"
	case strings.Contains(graph, "tonemapx="):
		return "tonemapx"
	default:
		return "cpu"
	}
}

func (m *Manager) measuredEncodeSpeed(spec runSpec, cmd Command) float64 {
	key := m.encodeSpeedKey(spec, cmd, cmd.hardwareReservation)
	m.encodeSpeedsMu.Lock()
	defer m.encodeSpeedsMu.Unlock()
	if m.encodeSpeeds == nil {
		return 0
	}
	sample, ok := m.encodeSpeeds.Get(key)
	if !ok || time.Since(sample.at) > speedSampleTTL {
		return 0
	}
	return sample.speed
}

// encodeBehindHold is how long after its last slow sample a conversion still
// counts as behind.
const encodeBehindHold = 30 * time.Second

// MayPreviewAhead says whether a preview nobody has asked for may be made
// beside what this server does now. It takes no place among the conversions,
// so it counts for nobody who asks how many run or whether one is free.
//
// Without a graphics chip there is no room beside any conversion. With one
// there is none while the processor converts all the same, for whomever: a card
// can refuse a film, or a step of it. Beside that it is the conversions that
// fall behind, and those of which nobody knows whether they do: live TV,
// archives, work for others, and any in its first seconds. Downloads and other
// work in the background are nobody's to wait for. A measurement that waits for
// a quiet server is: it would come out wrong.
func (m *Manager) MayPreviewAhead(video *core.StreamInfo) bool {
	return previewAheadFits(hoststat.SmallMemoryHost(), video) && m.roomForPreviewAhead(m.workingHardwareEncoder())
}

// FitsPreviewAhead is whether MayPreviewAhead can ever say yes to a video.
func (m *Manager) FitsPreviewAhead(video *core.StreamInfo) bool {
	return previewAheadFits(hoststat.SmallMemoryHost(), video)
}

// previewAheadFits keeps the decoder of a large video, a few hundred MB, off a
// server with little memory.
func previewAheadFits(smallHost bool, video *core.StreamInfo) bool {
	return !smallHost || !largePreviewVideo(video)
}

func (m *Manager) roomForPreviewAhead(chip bool) bool {
	if m.ConvertsOnProcessor() {
		return false
	}
	if at := m.encodeBehindAt.Load(); at != 0 && m.now().Sub(time.Unix(0, at)) < encodeBehindHold {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || vaapiCalibration.measuring() || m.slotViewers.Len() > 0 || m.livePrepEncodes > 0 || m.crowdedLocked("", "") {
		return false
	}
	if !chip {
		return m.encodingLocked("") == 0
	}
	for _, h := range m.slotHolders {
		if !h.released && h.priority != SlotBackground {
			return false
		}
	}
	for life := range m.encoders {
		if (life.encoding.Load() || life.runs.Load() > 0) && !life.speedKnown.Load() {
			return false
		}
	}
	return true
}

type encodeSpeedSample struct {
	at    time.Time
	speed float64
}

// Use successive FFmpeg progress reports to measure media produced per second.
// The cumulative speed includes startup and any time spent paused for the player.
func (s *Session) observeEncodeSpeedLocked(r *run) {
	sample := &r.speedSampler
	if s.liveInput && (!s.ownedRelay || s.liveInputGiven == nil || s.speculative) {
		*sample = encodeSpeedSampler{}
		return
	}
	if r.speedCommand.Args == nil || r.paused || r.stopped || r.finished || s.cur != r {
		*sample = encodeSpeedSampler{}
		return
	}
	if r.inputWait != nil && r.inputWait.EncoderInputWaitingForData() {
		// A boolean observation cannot establish how much of the window was
		// spent waiting. Drop it even if FFmpeg has sent no new progress.
		r.speedInputWaiting = true
		*sample = encodeSpeedSampler{}
		return
	}
	now := s.m.now()
	if r.speedInputWaiting {
		// Reports made before we observed recovery can still include source
		// wait. Start a new window from the first report after this point.
		r.speedInputReadyAt = now
		r.speedInputWaiting = false
	}
	r.progressMu.Lock()
	p := r.progress
	r.progressMu.Unlock()
	if p.Ended || p.Updated.Sub(r.started) < speedSampleWindow || now.Sub(p.Updated) > 2*speedSampleWindow {
		*sample = encodeSpeedSampler{}
		return
	}
	if p.Frame <= 0 || !p.Updated.After(sample.checkedAt) || !p.Updated.After(r.speedInputReadyAt) {
		return
	}
	key := s.m.encodeSpeedKey(r.spec, r.speedCommand, r.speedReservation)
	if sample.key != key {
		*sample = encodeSpeedSampler{key: key, baseline: p, checkedAt: p.Updated}
		if s.liveInput {
			prior := s.ladderSpeeds[r.track]
			if r.spec.Decision.Reason != lowerQualityForSpeed || prior.liveDevice != key.device || prior.liveDecode != key.hardwareDecode || prior.liveCodec != key.inputCodec {
				delete(s.ladderSpeeds, r.track)
			}
			sample.given, sample.first = s.liveInputGiven(r.requested)
			sample.delivered = p.Updated
			if r.spec.Info.Container == "hls" {
				sample.delivered = now
			}
			sample.live.since = p.Updated
		}
		return
	}
	sample.checkedAt = p.Updated
	elapsed := p.Updated.Sub(sample.baseline.Updated)
	if elapsed < speedSampleWindow {
		return
	}
	speed := float64(p.OutTime-sample.baseline.OutTime) / float64(elapsed)
	if key.fps > 0 && !r.spec.Info.Video().VariableFrameRate {
		fps := float64(key.fps) / 10
		if cap := r.spec.Decision.H264FrameRate; cap > 0 {
			fps = min(fps, cap)
		}
		speed = min(speed, float64(p.Frame-sample.baseline.Frame)/elapsed.Seconds()/fps)
	}
	produced := p.OutTime - sample.baseline.OutTime
	sample.baseline = p
	if speed < 0 || math.IsNaN(speed) || math.IsInf(speed, 0) || elapsed > 3*speedSampleWindow {
		sample.slow = 0
		sample.ladderSlow = 0
		sample.belowRealtime = 0
		sample.live = LiveEncodeSpeed{}
		sample.offered, sample.made, sample.window = 0, 0, 0
		return
	}

	if s.liveInput {
		// Only Ether's relay can reopen its existing input. The reader's
		// media clock, not arriving bytes, proves that it supplied enough.
		if r.produced == 0 || s.closed || r.stalled {
			*sample = encodeSpeedSampler{}
			return
		}
		var given time.Duration
		var first, arrival time.Time
		if r.spec.Info.Container == "hls" {
			// HLS keeps a sliding log, not a lifetime total. Only ask
			// for segments completed since the previous delivery.
			var pieces time.Duration
			pieces, arrival = s.liveInputGiven(sample.delivered.Add(time.Nanosecond))
			given, first = sample.given+pieces, sample.first
		} else {
			given, first = s.liveInputGiven(r.requested)
		}
		// A playlist reader advances by whole segments. Compare successive
		// deliveries and credit only the duration actually supplied. A new
		// reader, a late delivery or exhausted credit breaks the streak.
		if first.IsZero() || !first.Equal(sample.first) || given < sample.given {
			*sample = encodeSpeedSampler{}
			return
		}
		delta := given - sample.given
		if r.spec.Info.Container == "hls" {
			// Anchor the supplied duration to actual segment arrivals. Polls can
			// drift past segment boundaries. Require two deliveries on the same
			// timeline before treating queued pictures as sustained pressure.
			if delta > 0 {
				sample.continuous = !arrival.After(sample.suppliedUntil)
				if !sample.continuous {
					sample.suppliedUntil = arrival
				}
				sample.suppliedUntil = sample.suppliedUntil.Add(delta)
			}
			sample.delivered = now
		} else if delta > 0 {
			sample.continuous = true
			sample.suppliedUntil = time.Time{}
			if delta >= p.Updated.Sub(sample.delivered) {
				sample.suppliedUntil = p.Updated.Add(delta)
			}
			sample.delivered = p.Updated
		}
		ready := sample.continuous && p.Updated.Before(sample.suppliedUntil)
		sample.given, sample.first = given, first
		// A live encoder follows the input clock. Normal scheduling
		// jitter can leave three samples just below 1x. Count lost
		// media across the streak, bounding a burst by elapsed time.
		if ready && speed > 0 && speed < 1 && produced > 0 {
			sample.offered += delta
			sample.made += produced
			sample.window += elapsed
		} else {
			sample.offered, sample.made, sample.window = 0, 0, 0
		}
		lost := min(sample.offered, sample.window) - sample.made
		if height := sample.live.LowerHeight(p.Updated, key.height, speed, ready); height > 0 && lost >= time.Second/2 {
			// A viewer's choice caps live size. Even at an explicit size
			// keep the picture moving. If fewer pixels made no difference
			// (e.g. source decode is the bottleneck), stop losing detail.
			s.lowerForSpeedLocked(r, key, speed, height)
		}
		return
	}
	if s.encoder != nil {
		s.encoder.speedKnown.Store(true)
	}

	if speed < ladderWithdrawalSpeed {
		sample.ladderSlow++
	} else {
		sample.ladderSlow = 0
	}
	prior, sampled := s.ladderSpeeds[r.track]
	previous := prior.admission
	if !sampled {
		rung := r.track
		if s.isDASH() {
			rung = rungForDashTrack(r.track)
		}
		if rung >= 0 && rung < len(s.rungs) {
			admission, estimate := s.ladderRungSpeedLocked(rung)
			if admission >= ladderAdmissionSpeed {
				previous, prior.estimate = ladderAdmissionSpeed, estimate
			}
		}
	}
	if speed >= ladderAdmissionSpeed || sample.ladderSlow >= 2 || previous >= ladderWithdrawalSpeed {
		if s.ladderSpeeds == nil {
			s.ladderSpeeds = make(map[int]ladderSpeedSample)
		}
		if speed >= ladderWithdrawalSpeed || sample.ladderSlow >= 2 {
			s.ladderSpeeds[r.track] = ladderSpeedSample{admission: speed, estimate: speed}
		} else if !sampled {
			// Keep admission until a second slow sample confirms withdrawal.
			// The policy floor has no corresponding speed measurement.
			s.ladderSpeeds[r.track] = ladderSpeedSample{admission: previous, estimate: prior.estimate}
		}
		if s.dash != nil && (previous >= ladderWithdrawalSpeed) != (s.ladderSpeeds[r.track].admission >= ladderWithdrawalSpeed) {
			s.dash.mpd = nil
		}
	}
	m := s.m
	m.encodeSpeedsMu.Lock()
	if m.encodeSpeeds == nil {
		m.encodeSpeeds = lru.New(lru.Options[encodeSpeedKey, encodeSpeedSample]{MaxEntries: 512})
	}
	if speed < slowEncodeSpeed {
		m.encodeBehindAt.Store(now.UnixNano())
		sample.slow++
	} else {
		sample.slow = 0
	}
	// Remember a sustained smaller deficit for the next opening.
	// Keep the existing two-window threshold for an immediate change.
	if speed < 1 {
		sample.belowRealtime++
	} else {
		sample.belowRealtime = 0
	}
	if speed >= 1 || sample.slow >= 2 || sample.belowRealtime >= 3 {
		m.encodeSpeeds.Add(key, encodeSpeedSample{at: p.Updated, speed: speed})
	}
	m.encodeSpeedsMu.Unlock()

	next, height := r.next(), nextEncodeHeight(key.height)
	if sample.slow < 2 || !s.autoEncodeQuality || s.speculative || s.encodeQualityPinnedLocked(r.track) ||
		next > s.lastReq+3 || next >= s.total {
		return
	}
	s.lowerForSpeedLocked(r, key, speed, height)
}

func (s *Session) lowerForSpeedLocked(r *run, key encodeSpeedKey, speed float64, height int) {
	// A relay's encoder nobody has taken a piece from is on trial beside the producer on
	// air. A new run reads its input over, so the pieces of the run before would be counted
	// twice, and the change to it would repeat them.
	if s.ownedRelay && s.liveInput && !s.firstSentLogged {
		return
	}
	next := r.next()
	if height == 0 || r.planEnd > 0 && next >= r.planEnd ||
		!s.canChangeEncodeQualityLocked(r.track, next, r.planEnd) {
		return
	}
	// Continue from the first unpublished segment. A seek or rendition
	// request racing this restart still has normal ownership priority.
	d := lowerEncodeDecision(r.spec, height, lowerQualityForSpeed)
	if s.liveInput && !LiveStepHelped(s.ladderSpeeds[r.track].beforeLiveStep, speed) {
		// Size did not help. Read fewer pictures once on a high-rate
		// source, with the current size and the same device.
		fps := r.spec.Info.Video().FrameRate
		rate := max(24, fps/2)
		if fps <= 30 || d.H264FrameRate > 0 && d.H264FrameRate <= rate {
			return
		}
		d = lowerEncodeDecision(r.spec, key.height, lowerQualityForSpeed)
		d.H264FrameRate = rate
	}
	if s.capacityDecisions == nil {
		s.capacityDecisions = make(map[int]core.Decision)
	}
	s.capacityDecisions[r.track] = d
	if s.liveInput {
		if s.ladderSpeeds == nil {
			s.ladderSpeeds = make(map[int]ladderSpeedSample)
		}
		s.ladderSpeeds[r.track] = ladderSpeedSample{beforeLiveStep: speed, liveDevice: key.device, liveDecode: key.hardwareDecode, liveCodec: key.inputCodec}
	}
	if s.container == ContainerMPEGTS {
		if s.liveDiscontinuities == nil {
			s.liveDiscontinuities = make(map[int]bool)
		}
		s.liveDiscontinuities[next] = true
		s.playlist = nil
	}
	s.log.Info(d.Reason, "measuredSpeed", speed, "encoder", key.encoder, "height", d.MaxHeight, "segment", next)
	if err := s.startRunForLocked(next, false, d.Reason); err != nil {
		s.log.Warn("could not continue Auto quality", "segment", next, "err", err)
	}
}

func (s *Session) encodeQualityPinnedLocked(track int) bool {
	// A VOD HLS request selects a published rendition. Capacity and speed
	// can change its encoder, but only admission can change its quality.
	return s.fixedHLSEncodeQualityLocked() || s.qualityPinned || !s.adaptiveHLS && track != 0
}

func (s *Session) fixedHLSEncodeQualityLocked() bool {
	return !s.isDASH() && !s.liveInput
}

func (s *Session) canChangeEncodeQualityLocked(track, segment, end int) bool {
	if s.isDASH() || s.contract != nil || s.sourceLimitPicture != nil || s.staticTSQuality ||
		s.container != ContainerFMP4 && s.container != ContainerMPEGTS {
		return false
	}
	if track < 0 || track >= len(s.done) {
		return true
	}
	// A seek may restart into a range that was already published with a
	// different decoder configuration. Keep that range on its own clock.
	for n := range s.done[track] {
		if n >= segment && (end <= 0 || n < end) {
			return false
		}
	}
	return true
}

func (r *run) trackEncodeSpeed(cmd Command) {
	if !r.spec.Decision.EncodesVideo(r.spec.Info) || r.spec.ArchiveInput ||
		r.rtx || r.spec.FastStart {
		return
	}
	r.speedCommand = cmd
	r.speedReservation = cmd.hardwareReservation
	if process, ok := r.proc.(*hardwareProcess); ok {
		r.speedReservation = process.reservation
	}
}

// Evaluate the ordinary route for this particular rendition, rather than
// inheriting the base's speed or height.
func (s *Session) ladderSpeedAdmittedLocked(track int) bool {
	admission, _ := s.ladderRungSpeedLocked(track)
	return admission >= ladderAdmissionSpeed
}

// ladderRungSpeedLocked returns the policy value and the actual speed evidence.
// Admission can use a default or hysteresis even when neither is a speed estimate.
func (s *Session) ladderRungSpeedLocked(track int) (admission, estimate float64) {
	d := s.rungs[track].decision
	if !d.EncodesVideo(s.info) || s.m == nil || s.liveInput {
		return ladderAdmissionSpeed, 0
	}
	if sample, ok := s.ladderSpeeds[s.videoTrackForRung(track)]; ok {
		if sample.admission >= ladderWithdrawalSpeed {
			return max(sample.admission, ladderAdmissionSpeed), sample.estimate
		}
		return sample.admission, sample.estimate
	}
	if override, ok := s.capacityDecisions[s.videoTrackForRung(track)]; ok {
		d = override
	}
	return s.ladderDecisionSpeedLocked(d)
}

func (s *Session) ladderDecisionSpeedLocked(d core.Decision) (admission, estimate float64) {
	root := s.hardware()
	spec := runSpec{Info: s.info, Decision: d, Protocol: s.proto, AdaptiveHLS: s.adaptiveHLS}
	for _, device := range root.devices() {
		spec.Accel, spec.Features = device.hw, s.featuresForLocked(device)
		if s.forceCPU || !spec.usesHW() || graphFailure(spec) != nil {
			continue
		}
		if speed := s.m.measuredEncodeSpeed(spec, continuationCommand(spec)); speed > 0 {
			return speed, speed
		}
		// The graph is the estimate until progress gives a measurement.
		return ladderAdmissionSpeed, 0
	}
	spec.Accel, spec.Features = core.HWAccel{Name: AccelNone}, s.featuresForLocked(root)
	if s.m.opts.hardwareOnly || graphFailure(spec) != nil {
		return 0, 0
	}
	if speed := s.m.measuredEncodeSpeed(spec, continuationCommand(spec)); speed > 0 {
		return speed, speed
	}
	return ladderAdmissionSpeed, 0
}

// A negotiated H.264 limit alone never changes how the reader works.
func lighterLiveRate(s runSpec) bool {
	v := s.Info.Video()
	return s.LiveInput && s.Decision.Reason == lowerQualityForSpeed && v != nil && v.FrameRate > 30 && s.Decision.H264FrameRate == max(24, v.FrameRate/2)
}
