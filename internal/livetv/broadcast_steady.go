package livetv

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// Steady is the IPTV default: decode, normalise to one format, re-encode on
// a continuous timeline. Three things send a tune to the direct paths
// instead: a 4K or HDR source (Steady normalises to one SDR format, which
// would be a visible compromise), and a host without encode capacity left
// for another channel. A running channel is never degraded to admit another.

// steadyShape is the working format and output quality of one Steady channel.
type steadyShape struct {
	format      transcode.RawFormat
	bitrateKbps int
}

// Software cost of one Steady channel in cores, relative to 1080p30 (decode,
// deinterlace/scale, raw transfer and x264 encode), measured on motion
// content. A hardware encoder leaves decode and scaling on the CPU.
const (
	steadySoftwareCores1080p30 = 2.0
	steadyHardwareCores1080p30 = 0.45
)

func steadyCost(f transcode.RawFormat, hardware bool) float64 {
	if f.FPSNum <= 0 || f.FPSDen <= 0 {
		return 0
	}
	scale := float64(f.Width*f.Height) * float64(f.FPSNum) / float64(f.FPSDen) / (1920 * 1080 * 30)
	if hardware {
		return steadyHardwareCores1080p30 * scale
	}
	return steadySoftwareCores1080p30 * scale
}

// steadyRate snaps a probed frame rate onto a broadcast rate. Interlaced
// sources are deinterlaced field by field, so 1080i50 airs as 50p.
func steadyRate(v *core.StreamInfo) (int, int) {
	fps := 0.0
	if v != nil {
		fps = v.FrameRate
		if v.AverageFrameRate != nil && *v.AverageFrameRate > 0 && (fps <= 0 || fps > 120) {
			fps = *v.AverageFrameRate
		}
		if v.Interlaced && !v.HEVCFieldSequence && fps > 0 && fps <= 30.5 {
			fps *= 2
		}
	}
	if fps <= 0 || math.IsNaN(fps) {
		return 30, 1
	}
	rates := [][2]int{{24000, 1001}, {24, 1}, {25, 1}, {30000, 1001}, {30, 1}, {50, 1}, {60000, 1001}, {60, 1}}
	best, diff := rates[4], math.Inf(1)
	for _, r := range rates {
		if d := math.Abs(float64(r[0])/float64(r[1]) - fps); d < diff {
			best, diff = r, d
		}
	}
	return best[0], best[1]
}

// steadyBitrateFloor is the full-quality bitrate ceiling at up to 30 fps.
func steadyBitrateFloor(height int) int {
	return map[int]int{1080: 8000, 720: 5000, 576: 3000}[height]
}

// steadyShapeFor follows the source: its frame rate, its resolution up to
// 1080p, and a bitrate ceiling at or above its own. Rate control stays
// quality-targeted under that ceiling; there is no server-side cap.
func steadyShapeFor(info *core.MediaInfo) steadyShape {
	var v *core.StreamInfo
	if info != nil {
		v = info.Video()
	}
	num, den := steadyRate(v)
	height := 1080
	if v != nil && v.Height > 0 {
		switch {
		case v.Height >= 1000:
			height = 1080
		case v.Height >= 700:
			height = 720
		default:
			height = 576
		}
	}
	width := height * 16 / 9
	width -= width % 2
	fast := float64(num)/float64(den) > 31
	bitrate := steadyBitrateFloor(height)
	if fast {
		bitrate = bitrate * 3 / 2
	}
	source := 0
	if v != nil && v.BitrateKbps > 0 {
		source = v.BitrateKbps
	} else if info != nil && info.BitrateKbps > 0 {
		source = info.BitrateKbps
	}
	if source > 0 {
		bitrate = max(bitrate, min(25000, source*5/4))
	}
	return steadyShape{format: transcode.RawFormat{Width: width, Height: height, FPSNum: num, FPSDen: den, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"}, bitrateKbps: bitrate}
}

// Steady refusal codes, kept in session.steadyRefused. The direct paths read
// them: a session refused only for capacity or strain may later be handed
// off to Steady (steadyAllowed); the others never are.
const (
	steadyRefusedCopy         = "copy"
	steadyRefusedCapacity     = "capacity"
	steadyRefusedStrain       = "strain"
	steadyRefusedHDR          = "hdr"
	steadyRefusedUHD          = "uhd"
	steadyRefusedAudioOnly    = "audio-only"
	steadyRefusedVideoOnly    = "video-only"
	steadyRefusedNoTranscoder = "no-transcoder"
)

// steadyRefusal says why a probed source must not use Steady (a code and a
// log detail), or "".
func steadyRefusal(info *core.MediaInfo) (string, string) {
	if info == nil {
		return "", ""
	}
	v := info.Video()
	if v == nil {
		if info.AudioOnly() {
			return steadyRefusedAudioOnly, "audio-only source plays direct"
		}
		return "", ""
	}
	audio := false
	for _, st := range info.Streams {
		audio = audio || st.Type == "audio"
	}
	if !audio {
		// The continuous decoder pairs every picture with its sound.
		return steadyRefusedVideoOnly, "source without audio plays direct"
	}
	if aboveSteady(v) {
		return steadyRefusedUHD, "source above 1080p stays direct"
	}
	if hdrPicture(v) {
		return steadyRefusedHDR, "HDR source stays direct"
	}
	return "", ""
}

// aboveSteady reports a picture larger than Steady's own.
func aboveSteady(v *core.StreamInfo) bool { return v != nil && (v.Height > 1080 || v.Width > 1920) }

func hdrPicture(v *core.StreamInfo) bool {
	return v.DolbyVision || v.ColorTransfer == "smpte2084" || v.ColorTransfer == "arib-std-b67"
}

// steadyAllowed reports a session Steady could still take over: it was never
// refused, or refused only because capacity was short at the time.
func (s *Service) steadyAllowed(ss *session) bool { return s.steadyAllowedFor(ss, false) }

// steadyAllowedFor also allows a session that was refused for the size of its
// picture, if lesser says that a smaller one will do.
func (s *Service) steadyAllowedFor(ss *session, lesser bool) bool {
	ss.mu.Lock()
	c, refused, copyFirst := ss.info.Channel, ss.steadyRefused, ss.copyFirst
	ss.mu.Unlock()
	if copyFirst || !s.useBroadcast(c) || c.Kind != "iptv" {
		return false
	}
	return refused == "" || refusedForNow(refused) || refused == steadyRefusedUHD && lesser
}

// refusedForNow reports a refusal that says nothing against the source.
func refusedForNow(code string) bool {
	switch code {
	case steadyRefusedCopy, steadyRefusedCapacity, steadyRefusedStrain:
		return true
	}
	return false
}

// canEscalateSteady reports whether an IPTV relay that requires video
// transcoding can hand off to the shared Steady pipeline right now.
func (s *Service) canEscalateSteady(info core.MediaInfo) bool {
	if _, ok := s.transcoder().(transcode.ContinuousRunner); !ok {
		return false
	}
	if _, ok := s.transcoder().(continuousBudget); !ok {
		return false
	}
	if code, _ := steadyRefusal(&info); code != "" {
		return false
	}
	if s.broadcasts.steadyStrained() {
		return false
	}
	ok, _, _ := s.steadyCapacity(steadyShapeFor(&info).format)
	return ok
}

// steadyLoad is the estimated CPU of every running continuous output.
func (r *broadcastRegistry) steadyLoad(hardware bool) float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	load := 0.0
	for _, b := range r.outputs {
		// Stopped outputs can remain in the registry until its next sweep.
		// They must not reserve capacity for a subsequent tune.
		b.mu.Lock()
		if !b.closed {
			load += steadyCost(b.format, hardware)
		}
		b.mu.Unlock()
	}
	return load
}

func (r *broadcastRegistry) running(key broadcastKey) *broadcast {
	r.mu.Lock()
	defer r.mu.Unlock()
	b := r.outputs[key]
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || (b.ctx != nil && b.ctx.Err() != nil) {
		return nil
	}
	return b
}

// broadcastPixelFormat returns "nv12" when the active hardware encoder accepts
// NV12 directly without a software format conversion, and "yuv420p" for
// software encoders or backends whose raw NV12 input is unprobed.
func (s *Service) broadcastPixelFormat() string {
	if s.transcoder() == nil {
		return "yuv420p"
	}
	hw := s.transcoder().HWAccel()
	switch hw.Name {
	case transcode.AccelQSV, transcode.AccelVAAPI, transcode.AccelVideoToolbox, transcode.AccelNVENC:
		if slices.Contains(hw.Encoders, "h264_"+hw.Name) {
			return "nv12"
		}
	}
	return "yuv420p"
}

func (s *Service) steadyShapeFor(info *core.MediaInfo) steadyShape {
	shape := steadyShapeFor(info)
	shape.format.PixelFormat = s.broadcastPixelFormat()
	return shape
}

// continuousBudget is a transcoder that can size continuous outputs.
type continuousBudget interface {
	ContinuousBudget() (cores float64, hardware bool)
}

// errSteadyRefused reports a tune Steady declined; the caller takes a direct
// path. The session's steadyRefused holds the reason.
var errSteadyRefused = errors.New("live TV: continuous output declined")

// steadyCapacity reports whether one more output of format f fits the host.
// A transcoder that cannot size continuous outputs runs none for IPTV.
func (s *Service) steadyCapacity(f transcode.RawFormat) (bool, float64, float64) {
	source, ok := s.transcoder().(continuousBudget)
	if !ok {
		return false, 0, 0
	}
	budget, hardware := source.ContinuousBudget()
	load := s.broadcasts.steadyLoad(hardware)
	return load+steadyCost(f, hardware) <= budget, load, budget
}

// steadyStrainLag is the publication lag at which running outputs no longer
// leave real-time headroom for another: a third of an Apple player's 3 s
// stale-playlist budget at 2 s segments.
const steadyStrainLag = time.Second

// steadyStrained reports a running continuous output that is falling behind
// real time: its encoder queue is repeating pictures, or a segment was
// published late within the last minute. A new channel would only make every
// running one worse, so it plays direct instead.
func (r *broadcastRegistry) steadyStrained() bool {
	r.mu.Lock()
	outputs := make([]*broadcast, 0, len(r.outputs))
	for _, b := range r.outputs {
		outputs = append(outputs, b)
	}
	r.mu.Unlock()
	for _, b := range outputs {
		b.mu.Lock()
		for _, rendition := range b.renditions {
			rendition.queue.mu.Lock()
			repeating := rendition.queue.repeating
			rendition.queue.mu.Unlock()
			lagging := false
			if lag, ok := rendition.encoder.(interface{ RecentPublishLag() time.Duration }); ok {
				lagging = lag.RecentPublishLag() > steadyStrainLag
			}
			if repeating || lagging {
				b.mu.Unlock()
				return true
			}
		}
		b.mu.Unlock()
	}
	return false
}

// steadyAdmission is a probed first input for a new Steady output.
type steadyAdmission struct {
	shape       steadyShape
	link        *steadyLink
	info        *core.MediaInfo
	startBudget time.Duration           // post-probe output startup window
	outage      bool                    // every candidate returned a confirmed source failure
	grant       *transcode.ChannelGrant // the output's first encoder; nil if the transcoder reserves none
	started     func()                  // the output is running, or did not start

	sourceOpenElapsed, probeElapsed, pictureElapsed time.Duration
}

func confirmedSteadyOutage(candidates int, failures []TuneInputFailure) bool {
	if candidates == 0 || len(failures) != candidates {
		return false
	}
	for _, failure := range failures {
		if !(failure.UpstreamStatus >= 400 && failure.UpstreamStatus != http.StatusTooManyRequests ||
			failure.Code == "network" || failure.Code == "dns") {
			return false
		}
	}
	return true
}

// admitSteady probes the best input of channel c through a relay grant that
// the output's first decoder then reuses, so the decoder starts from the
// bytes the probe already read on the same provider connection. It returns
// a refusal reason when the tune must take a direct path.
func (s *Service) admitSteady(ctx context.Context, c Channel) (*steadyAdmission, string, string, error) {
	return s.admitSteadySeed(ctx, c, broadcastKey{channelID: c.ID}, "", time.Time{}, nil, nil, nil)
}

func (s *Service) admitSteadySeed(ctx context.Context, c Channel, key broadcastKey, multiviewGroup string, until time.Time, direct *directStreamState, manifest *cachedManifest, relaySeed **steadyLink) (admitted *steadyAdmission, _, _ string, _ error) {
	if _, ok := s.transcoder().(continuousBudget); !ok {
		return nil, steadyRefusedNoTranscoder, "transcoder runs no continuous outputs", nil
	}
	if s.broadcasts.steadyStrained() {
		return nil, steadyRefusedStrain, "running channels are falling behind real time", nil
	}
	rockSolid := s.stabilityPreset(c) == stabilityRockSolid
	// Refuse before touching the provider when not even the smallest
	// broadcast shape would fit.
	smallest := transcode.RawFormat{Width: 1024, Height: 576, FPSNum: 25, FPSDen: 1}
	if ok, load, budget := s.steadyCapacity(smallest); !ok && !rockSolid {
		return nil, steadyRefusedCapacity, "encode capacity in use (" + formatCores(load) + " of " + formatCores(budget) + " cores)", nil
	}
	grant, started, err := s.reserveSteadyEncoder(ctx, key, multiviewGroup, smallest, until)
	if err != nil {
		if errors.Is(err, transcode.ErrTooManyTranscodes) && !c.Transcode {
			return nil, steadyRefusedCapacity, "every encoder is in use", nil
		}
		// The direct path of a channel that is always converted needs one as well.
		return nil, "", "", err
	}
	defer func() {
		if admitted != nil {
			admitted.grant, admitted.started = grant, started
		} else {
			grant.Release()
			started()
		}
	}()
	candidates := keptFirst(ctx, s.runningFirst(ctx, c, s.orderedSourceCandidates(c)))
	probed, failures, silent, radio, last := s.raceSteadyInputsSeed(ctx, c, candidates, direct, manifest)
	if radio && probed == nil {
		return nil, steadyRefusedAudioOnly, "audio-only source plays direct", nil
	}
	if probed == nil && silent {
		return nil, steadyRefusedVideoOnly, "all playable candidates lack audio; trying direct fallback", nil
	}
	if probed == nil && !errors.Is(last, ErrProviderBusy) && !errors.Is(last, ErrProviderAccountInactive) && s.coldFallbackAllowed(c) && ctx.Err() == nil {
		// Start the selected slate on the continuous output. Its planner
		// keeps retrying the provider without interrupting the viewer.
		probed = &steadyAdmission{shape: s.steadyShapeFor(nil), outage: confirmedSteadyOutage(len(candidates), failures)}
	}
	if probed == nil {
		if ctx.Err() != nil && len(failures) == 0 {
			last = ctx.Err()
		}
		detail := *Diagnose("source_start", last)
		detail.Inputs = failures
		return nil, "", "", &detail
	}
	plays := func(code, detail string) (*steadyAdmission, string, string, error) {
		if relaySeed != nil && probed.link != nil && probed.info != nil && probed.info.Container == "mpegts" {
			// Keep the already-probed TS tap open for the direct start.
			// Its own grant still performs the normal source and header checks.
			if g := s.sessionGrant(probed.link.ss); g != nil {
				g.backupWaiting.Store(false)
			}
			*relaySeed = probed.link
		} else {
			probed.link.close(s)
		}
		return nil, code, detail, nil
	}
	if probed.info != nil && probed.info.Video() == nil {
		return plays(steadyRefusedAudioOnly, "audio-only source plays direct")
	}
	if code, detail := steadyRefusal(probed.info); code != "" {
		return plays(code, detail)
	}
	code, detail := s.steadyAllocation(c, probed.shape.format)
	if code != "" {
		return plays(code, detail)
	}
	if probed.link != nil && len(candidates) > 0 && probed.link.src.ID != candidates[0].ID {
		s.logger().Info("live admission switched source", append([]any{"channel", c.ID, "from", candidates[0].ID, "to", probed.link.src.ID}, s.duplicateFailoverLogAttrs(c, candidates[0], probed.link.src)...)...)
		s.emitSourceFailover(c, candidates[0].ID, probed.link.src.ID, "admission failover", "broadcast")
	}
	return probed, "", "", nil
}

// errSteadyStarted says that somebody else's start of the same channel has ended
// while this one waited for it.
var errSteadyStarted = errors.New("live TV: another start of this channel has ended")

// steadyStartWait bounds that wait: no longer than a start of one's own may last.
const steadyStartWait = steadyProbeBudget + iptvStartFloor

// steadyStart is a channel whose output is being started with an encoder in hand.
type steadyStart struct {
	n    int
	done chan struct{} // closed when one of them has ended
}

// reserveSteadyEncoder takes the encoder of a new output before a line at the
// provider is opened for it; started must be called once the output runs or did
// not start. Without a free encoder it waits for a start of the same channel that
// is under way, until the given time, and returns errSteadyStarted. The grant is
// nil if the transcoder reserves none.
func (s *Service) reserveSteadyEncoder(ctx context.Context, key broadcastKey, multiviewGroup string, f transcode.RawFormat, until time.Time) (_ *transcode.ChannelGrant, started func(), _ error) {
	source, ok := s.transcoder().(interface {
		ReserveChannelEncoder(context.Context, transcode.ChannelWork, string) (*transcode.ChannelGrant, error)
	})
	if !ok {
		return nil, func() {}, nil
	}
	work := transcode.ChannelWork{Codec: "h264", Height: f.Height, WorkingHeight: f.Height, FPSNum: f.FPSNum, FPSDen: f.FPSDen}
	// One step: whoever is refused sees the start that has the encoder.
	reserve := func() (*transcode.ChannelGrant, <-chan struct{}, error) {
		s.steadyStartMu.Lock()
		defer s.steadyStartMu.Unlock()
		start := s.steadyStarts[key]
		grant, err := source.ReserveChannelEncoder(recorderOf(ctx).withEncoder(ctx), work, multiviewGroup)
		if err == nil {
			recorderOf(ctx).giveEncoder()
		}
		if err != nil {
			if start != nil {
				return nil, start.done, err
			}
			return nil, nil, err
		}
		if start == nil {
			start = &steadyStart{done: make(chan struct{})}
			if s.steadyStarts == nil {
				s.steadyStarts = map[broadcastKey]*steadyStart{}
			}
			s.steadyStarts[key] = start
		}
		start.n++
		return grant, nil, nil
	}
	grant, other, err := reserve()
	for errors.Is(err, transcode.ErrTooManyTranscodes) && other == nil && ctx.Err() == nil && s.broadcasts.makeRoom(ctx, nil) {
		grant, other, err = reserve()
	}
	if err == nil {
		return grant, sync.OnceFunc(func() { s.endSteadyStart(key) }), nil
	}
	left, end := patienceOf(ctx).begin()
	defer end()
	if wait := min(time.Until(until), left); errors.Is(err, transcode.ErrTooManyTranscodes) && other != nil && wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-other:
			return nil, nil, errSteadyStarted
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-timer.C:
		}
	}
	return nil, nil, err
}

func (s *Service) endSteadyStart(key broadcastKey) {
	s.steadyStartMu.Lock()
	defer s.steadyStartMu.Unlock()
	start := s.steadyStarts[key]
	close(start.done)
	if start.n--; start.n == 0 {
		delete(s.steadyStarts, key)
	} else {
		start.done = make(chan struct{})
	}
}

func formatCores(v float64) string {
	b, _ := json.Marshal(math.Round(v*10) / 10)
	return string(b)
}

// probeSteadyLink probes a link's input through its own plain grant. The
// relay resumes a Steady grant's next reader where its previous one stopped:
// probing through the link would start the decoder at the probe's position,
// near the live edge, instead of at the stability reserve. A transport
// stream's probe still shares the link's one provider connection (the tap).
//
// waited is the time the input took to its first keyframe. It does not count
// against budget. Without one, last tells whether this is the last input that is
// left: ffmpeg may play what Ether finds no keyframe in.
func (s *Service) probeSteadyLink(life context.Context, sniffBudget, budget time.Duration, c Channel, link *steadyLink, last func() bool) (_ *core.MediaInfo, waited time.Duration, _ error) {
	ctx, stop := context.WithTimeout(life, budget)
	defer stop()
	began := time.Now()
	link.ss.mu.Lock()
	ephemeral := link.ss.ephemeral
	direct := link.ss.direct
	inputSrc := link.ss.inputSource
	inputURL := link.ss.inputURL
	inputHeaders := link.ss.inputHeaders
	link.ss.mu.Unlock()
	probe := &session{
		ctx:             link.ss.ctx,
		cancel:          func() {},
		info:            SessionInfo{ID: "probe-" + c.ID, Channel: c},
		ephemeral:       ephemeral,
		direct:          direct,
		sniffedManifest: link.ss.cachedMasterFor(inputURL),
		inputSource:     inputSrc,
		inputURL:        inputURL,
		inputHeaders:    inputHeaders,
	}
	grant := link.src
	grant.URL = inputURL
	if err := s.grantInput(probe, grant, inputHeaders); err != nil {
		return nil, waited, err
	}
	defer s.revokeInput(probe)
	// The probe opens the input on behalf of the link. Preserve its turn
	// before releasing the temporary grant, even when the sniff failed.
	if parent, child := s.sessionGrant(link.ss), s.sessionGrant(probe); parent != nil && child != nil {
		defer parent.early.inherit(&child.early)
	}
	s.setInputAdmission(probe, true)
	s.markStart(life, probe, s.startsAgain(link.ss))
	// The link's own grant already booked and waited any provider tune gap for
	// this tune; probing the same input must not pace against itself.
	s.markInputPaced(probe)
	// Read through the shared tap first: ffprobe sees only the loopback HTTP
	// status and would otherwise hide the provider’s actual refusal.
	sniffCtx := ctx
	if sniffBudget > 0 {
		var stopSniff context.CancelFunc
		sniffCtx, stopSniff = context.WithTimeout(ctx, sniffBudget)
		defer stopSniff()
	}
	prefix, _, err := s.sniffInput(sniffCtx, probe, 1)
	if err != nil {
		return nil, waited, Diagnose("input_sniff", err)
	}
	if err := s.followLogin(ctx, link.ss, probe, grant, inputHeaders); err != nil {
		return nil, waited, err
	}
	if len(prefix) > 0 && prefix[0] == 0x47 {
		waiting := time.Now()
		found := s.awaitOpeningKey(life, probe, copyCutWait)
		waited = time.Since(waiting)
		if err := life.Err(); err != nil {
			return nil, waited, err
		}
		if !found && !last() {
			return nil, waited, errNoKeyframe()
		}
		var again context.CancelFunc
		ctx, again = context.WithDeadline(life, began.Add(budget+waited))
		defer again()
	}
	if direct != nil {
		dURL, dRawHdrs, dHdrs, _, dGen, _, _ := direct.current()
		if dGen > link.directGen && dURL != "" {
			link.ss.mu.Lock()
			link.ss.inputURL = dURL
			link.ss.inputHeaders = dHdrs
			link.ss.inputSource.URL = dURL
			link.ss.inputSource.Headers = dRawHdrs
			link.ss.mu.Unlock()
			link.src.URL = dURL
			link.src.Headers = dRawHdrs
			link.directGen = dGen
			s.inputRelay.mu.Lock()
			ig := s.inputRelay.bySess[link.ss]
			s.inputRelay.mu.Unlock()
			if ig != nil {
				ig.syncDirect()
			}
		}
	}
	// Attach the link's grant to the open stream tap before probe's deferred
	// revokeInput runs, so revoking the probe does not close the provider
	// connection right before the decoder opens it.
	s.retainProbedTap(probe, link.ss)
	info, err := s.probeSessionInput(ctx, probe)
	if err != nil {
		return nil, waited, Diagnose("probe", err)
	}
	return info, waited, nil
}

// followLogin gives link the sign-in on which probe has opened their input. The one
// they both began with was refused.
func (s *Service) followLogin(ctx context.Context, link, probe *session, src StreamSource, headers http.Header) error {
	r := &s.inputRelay
	r.mu.Lock()
	from, to := r.bySess[link], r.bySess[probe]
	r.mu.Unlock()
	if from == nil || to == nil || from.login == to.login {
		return nil
	}
	if err := s.grantInputForContext(ctx, link, src, headers, from.steady, from.lead); err != nil {
		return err
	}
	s.setInputAdmission(link, true)
	s.markInputPaced(link)
	return nil
}

func (s *Service) retainProbedTap(from, into *session) {
	if from == nil || into == nil {
		return
	}
	r := &s.inputRelay
	r.mu.Lock()
	fg := r.bySess[from]
	ig := r.bySess[into]
	r.mu.Unlock()
	if fg == nil || ig == nil || ig.ctx.Err() != nil {
		return
	}
	fg.mu.Lock()
	t := fg.tap
	cm := fg.manifest
	fg.mu.Unlock()
	if cm != nil && cm.isMaster && ig.rootURL() == cm.raw {
		ig.setManifest(cm)
		into.setSniffedManifest(cm)
	}
	if t == nil {
		return
	}
	t.mu.Lock()
	ok := !t.closed && !t.isManifest
	if ok {
		t.refs[ig] = struct{}{}
		t.growLocked()
	}
	t.mu.Unlock()
	if ok {
		ig.setTap(t)
	}
}

// steadyInputFormat names the demuxer of a probed live input.
func steadyInputFormat(info *core.MediaInfo) string {
	if info == nil {
		return ""
	}
	switch info.Container {
	case "hls", "mpegts":
		return info.Container
	}
	return ""
}

// cachedInputFormat reads the demuxer of a granted input from the probe
// cache without probing; a recovery never waits for ffprobe.
func (s *Service) cachedInputFormat(ss *session) string {
	key := probeCacheKey(ss)
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	if entry, ok := s.probeCache[key]; ok {
		return steadyInputFormat(&entry.info)
	}
	return ""
}

// reserveDirectViewer moves a tune Steady refused from the channel output's
// shared stream budget to its own viewer reservation, as any direct session.
func (s *Service) reserveDirectViewer(ctx context.Context, u *core.User, caps core.ClientCaps, ss *session) error {
	limiter, ok := s.o.Playback.(channelLimiter)
	if !ok {
		return nil
	}
	ss.mu.Lock()
	reserved := ss.reserved
	ss.mu.Unlock()
	if ss.recorder != nil {
		return nil
	}
	reserve := func() error {
		return ss.reservePlace(func(id string) error { return limiter.BeginChannel(u, caps, id) })
	}
	ss.mu.Lock()
	ss.paused.reserve = reserve
	ss.mu.Unlock()
	if !reserved { // it settles for its place once it has a picture
		return nil
	}
	ss.endGroup(limiter)
	tx, _ := ctx.Value(deviceSwitchKey{}).(*deviceSwitch)
	if err := tx.reserve(ctx, reserve); err != nil {
		ss.mu.Lock()
		ss.reserved = false
		ss.mu.Unlock()
		return err
	}
	return nil
}

// probeCacheKey is the live probe cache key of a granted input (upstream URL
// and headers, never the per-tune relay token).
func probeCacheKey(ss *session) string {
	ss.mu.Lock()
	raw, headers, caps := ss.inputURL, ss.inputHeaders, ss.caps
	ss.mu.Unlock()
	key := raw
	if len(headers) != 0 {
		encoded, _ := json.Marshal(headers)
		key = stableID(raw, string(encoded))
	}
	if caps.MaxHeight > 0 || caps.MaxBitrateKbps > 0 {
		key = stableID(key, variantClass(core.ClientCaps{MaxHeight: caps.MaxHeight, MaxBitrateKbps: caps.MaxBitrateKbps}))
	}
	return key
}

// A free output goes to the channel that needs it now. A later
// handoff can use only capacity left over by running viewers.
func (s *Service) steadyAllocation(c Channel, f transcode.RawFormat) (string, string) {
	if s.broadcasts.steadyStrained() {
		return steadyRefusedStrain, "running channels are falling behind real time"
	}
	if s.stabilityPreset(c) == stabilityRockSolid {
		return "", ""
	}
	if _, ok := s.transcoder().(continuousBudget); !ok {
		return steadyRefusedNoTranscoder, "transcoder runs no continuous outputs"
	}
	if fits, load, budget := s.steadyCapacity(f); !fits {
		return steadyRefusedCapacity, "encode capacity in use (" + formatCores(load) + " of " + formatCores(budget) + " cores)"
	}
	return "", ""
}

func (s *Service) continuousBudget() (float64, bool) {
	if source, ok := s.transcoder().(continuousBudget); ok {
		return source.ContinuousBudget()
	}
	return 0, false
}
