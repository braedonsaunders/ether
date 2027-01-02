package transcode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type decoderBuffer struct {
	arrived time.Time
	held    bool
	data    []byte
	video   *rawVideoBuffer
}

type continuousDecoder struct {
	libraryRoute string // decoder used by the library conversion path
	took         func() // notes that playout took a picture
	*continuousProcess
	frames            chan RawFrame
	readErr           error
	workers           sync.WaitGroup
	reads             [2]atomic.Int64
	closeOnce         sync.Once
	releaseLookahead  func()
	videoPool         *rawVideoPool
	videoRoute        core.HWAccel
	hardwareFault     chan struct{}
	faultOnce         sync.Once
	faultReason       string // published by closing hardwareFault
	faultLine         string // ffmpeg's own, published with it
	args              []string
	decodeUnsupported atomic.Bool
	decodeDeviceFault atomic.Bool
	videoStarved      atomic.Bool
	newestVideo       atomic.Int64 // latest decoded picture, even if its stamp queue filled
	firstVideo        time.Duration
	pendingSound      []byte
	trimmedSound      int64
	stampDeadline     time.Time
	lastSound         time.Time
	catchUntil        time.Time
	silentOpening     bool         // assembler only, until the first PCM tick
	audioStart        atomic.Int64 // first audio frame's source PTS (ns), -1 until seen
	// waitingSince is when the assembler began waiting for one stream (unix
	// ns, 0 while not waiting); other is the queue of the stream it is not
	// waiting for. Together they tell a starving stream from a quiet input.
	waitingSince atomic.Int64
	awaySince    atomic.Int64 // since when sound has come without a picture going in
	flowing      atomic.Int64 // how long the other stream has gone on arriving, 0 while it stands still
	liveInput    bool
	interleave   []func()
	sincePicture int                // distance to the previous retained picture during thinning
	kept         [2][]decoderBuffer // taken out of a full queue to see whether more arrives
	alone        *soundAlone        // goes on with the sound while the picture is away; assembler only
	picturesIn   func() (PictureCount, bool)
	queuedSince  atomic.Int64 // one stream has a backlog while the other waits
	otherStream  atomic.Int64 // reads index of the stream not waited for
	otherAtWait  atomic.Int64 // its buffers read when the wait began
	errorLines   atomic.Int64 // decoder error lines on stderr
	errorsAtWait atomic.Int64
	// fillSkipped counts filler ticks liveFill dropped; lastPTS is the newest
	// picture's source time (ns), for live diagnostics.
	fillSkipped atomic.Int64
	lastPTS     atomic.Int64
	// Queue depths for live diagnostics: picture timestamps parsed from
	// stderr, raw pictures and raw sound read from ffmpeg's sockets.
	ptsQ      chan livePictureStamp
	vq, aq    chan decoderBuffer
	ptsLines  atomic.Int64
	assembled atomic.Int64
	stage     atomic.Int32 // where the assembler waits: 1 picture, 2 stamp, 3 sound, 4 handoff
}

// StarvingErrors is Starving plus whether the decoders reported errors
// during the wait: a codec change floods them, interleave jitter does not.
func (d *continuousDecoder) StarvingErrors() (time.Duration, bool) {
	starved := d.Starving()
	if starved > 0 && d.errorLines.Load() > d.errorsAtWait.Load() {
		return starved, true
	}
	// Without decoder errors, measure the sustained imbalance. Time spent
	// waiting for both streams before a brief burst is ordinary TS jitter.
	if since := d.queuedSince.Load(); starved > 0 && since != 0 {
		return min(starved, time.Since(time.Unix(0, since))), false
	}
	return 0, false
}

// PictureAway is how long the provider has been sending sound without a picture.
func (d *continuousDecoder) PictureAway() time.Duration {
	if since := d.awaySince.Load(); since != 0 {
		return time.Since(time.Unix(0, since))
	}
	return 0
}

// Starving reports how long one elementary stream has delivered nothing
// while the other keeps flowing: the first sign of a codec or stream-set
// change, before ErrInputChanged.
// A plain input stall stops both streams; only a stream that keeps arriving
// (three buffers since the wait began) marks the waited one as starving.
func (d *continuousDecoder) Starving() time.Duration {
	flowing := time.Duration(d.flowing.Load())
	if flowing == 0 {
		return 0
	}
	other := d.otherStream.Load()
	if d.reads[other].Load()-d.otherAtWait.Load() < 3 {
		return 0
	}
	return flowing
}

func (m *Manager) StartDecoder(ctx context.Context, r DecoderRequest) (Decoder, error) {
	if e := validateRaw(r.Format); e != nil {
		return nil, e
	}
	// Provider credentials and playlist rewriting belong to livetv's grantInput.
	// Refuse a raw remote input rather than accidentally expose it through argv.
	if len(r.InputHeaders) > 0 {
		return nil, errors.New("transcode: grant input headers through the loopback relay before decoding")
	}
	m.awaitFirstLook(ctx)
	u, e := url.Parse(r.InputURL)
	if e != nil {
		return nil, errors.New("transcode: invalid decoder input")
	}
	if u.Scheme != "" && !filepath.IsAbs(r.InputURL) {
		ip := net.ParseIP(u.Hostname())
		if u.Scheme != "http" || ip == nil || !ip.IsLoopback() || u.User != nil {
			return nil, errors.New("transcode: decoder requires a local file or loopback HTTP grant")
		}
	}
	if r.Loop && (r.Live || (u.Scheme != "" && !filepath.IsAbs(r.InputURL))) {
		return nil, errors.New("transcode: Loop requires a local non-live file")
	}
	if r.InputURL == "" || r.Offset < 0 {
		return nil, errors.New("transcode: invalid decoder input or offset")
	}
	if r.Seeked && (r.Live || r.Loop) {
		return nil, errors.New("transcode: indexed input must be non-live and non-looping")
	}
	if r.Live {
		return m.startLiveDecoder(ctx, r, u)
	}
	return m.startRawDecoder(ctx, r, u, liveDecodeGraph{})
}

func (m *Manager) startRawDecoder(ctx context.Context, r DecoderRequest, u *url.URL, hardware liveDecodeGraph) (*continuousDecoder, error) {
	return m.startRawDecoderFor(m.hardware(), ctx, r, u, hardware)
}

func (m *Manager) startRawDecoderFor(st *hardwareState, ctx context.Context, r DecoderRequest, u *url.URL, hardware liveDecodeGraph) (*continuousDecoder, error) {
	if st == nil {
		st = m.hardware()
	}
	var library *libraryDecode
	if r.Convert && !r.Live {
		plan, err := planLibraryDecode(st, r)
		if err != nil {
			return nil, err
		}
		library = &plan
	}
	sockets := make([]*rawSocket, 0, 2)
	for range 2 {
		s, e := newRawSocket()
		if e != nil {
			for _, s := range sockets {
				s.close()
			}
			return nil, e
		}
		sockets = append(sockets, s)
	}
	ok := false
	defer func() {
		if !ok {
			for _, s := range sockets {
				s.close()
			}
		}
	}()
	f := r.Format
	args := m.continuousDecoderArgsFor(st, r, u, hardware, library, sockets[0].url(), sockets[1].url())
	// One stamp per picture, parsed from showinfo. ffmpeg's filter thread runs
	// ahead of the sockets by its own queues, so stamps may lead pictures by
	// dozens; the queue holds far more than that.
	pts := make(chan livePictureStamp, 4096)
	var gap time.Duration
	d := &continuousDecoder{liveInput: r.Live, videoRoute: core.HWAccel{Name: AccelNone}, args: args, picturesIn: r.PicturesIn}
	if library != nil {
		d.libraryRoute = library.route
	}
	if len(hardware.input) > 0 {
		d.hardwareFault = make(chan struct{})
		d.videoRoute = st.hw
	}
	d.audioStart.Store(-1)
	cmd := Command{Path: st.ffmpeg, Args: args, hardwareDevice: st.hw.Device}
	if len(hardware.input) != 0 {
		cmd.hardwareBackend = st.hw.Name
		cmd.hardwareDecodeOnly, cmd.hardwareTry = true, true
		cmd.hardwareLoad.amdUHDDecode = st.feat.amdVAAPIUHDHEVC(st.hw, r.InputVideo)
	}
	if library != nil && len(library.graph.input) > 0 && r.DecodeOwner != "" && st.feat.amdVAAPIUHDHEVC(st.hw, r.InputVideo) {
		cmd.hardwareBackend = st.hw.Name
		cmd.hardwareDecodeOnly, cmd.hardwareTry = true, true
		cmd.hardwareLoad.amdUHDDecode = true
		cmd.hardwareOwner = hardwareOwner{manager: m, session: r.DecodeOwner}
	}
	p, e := m.startContinuousCommand(ctx, cmd, true, sockets, nil, func(line string) {
		if !r.Live {
			return
		}
		if d.hardwareFault != nil {
			reason := liveHardwareFault(line)
			if (hardwareInitCheck{device: true}).failed(line) {
				d.decodeDeviceFault.Store(true)
			}
			if unsupportedHardwareDecode(line) {
				d.decodeUnsupported.Store(true)
				reason = unsupportedDecodeReason
			}
			if reason != "" {
				d.faultOnce.Do(func() {
					d.faultReason, d.faultLine = reason, line
					close(d.hardwareFault)
				})
			}
		}
		if !strings.Contains(line, "showinfo") && (strings.Contains(line, "rror") || strings.Contains(line, "Invalid data")) {
			d.errorLines.Add(1)
		}
		if missing := liveVideoGap(line); missing > 0 {
			gap = missing
		}
		for _, stamp := range liveLogStamps(line) {
			if stamp.sound {
				if at := stamp.at(1, 48000); at >= 0 {
					d.audioStart.CompareAndSwap(-1, int64(at))
				}
				continue
			}
			d.ptsLines.Add(1)
			// Never block ffmpeg's log. A log reader that waits for the assembler
			// stalls ffmpeg itself (it cannot write its next line), and with it
			// the pictures the assembler is waiting for: a deadlock that froze
			// live channels every 25-45 s whenever stamps ran 16 ahead of pictures.
			at := stamp.at(f.FPSDen, f.FPSNum)
			d.newestVideo.Store(int64(at))
			select {
			case pts <- livePictureStamp{at, gap}:
			default:
			}
			gap = 0
		}
	})
	if e != nil {
		return nil, e
	}
	reading, assembled := decoderLookahead(f, r.Live)
	videoCapacity, releaseVideo := ReserveRawLookahead(f, 2, reading)
	capacity, releaseFrames := ReserveRawLookahead(f, 0, assembled)
	d.releaseLookahead = func() {
		releaseVideo()
		releaseFrames()
	}
	d.continuousProcess, d.frames = p, make(chan RawFrame, capacity)
	if l := m.channels; l != nil {
		charge := l.addDecoder(f)
		d.took = func() { l.decoderTook(charge) }
		go func() { <-p.done; l.removeDecoder(charge) }()
	}
	// Read both sockets independently: muxer scheduling may deliver many audio
	// blocks before the next picture. Bounded queues propagate prewarm pressure.
	vq := make(chan decoderBuffer, videoCapacity)
	aq := make(chan decoderBuffer, 32)
	d.ptsQ, d.vq, d.aq = pts, vq, aq
	videoPool := &rawVideoPool{size: f.Width * f.Height * 3 / 2}
	d.videoPool = videoPool
	for i, ch := range []chan decoderBuffer{vq, aq} {
		d.workers.Add(1)
		go func(s *rawSocket, ch chan decoderBuffer, video bool) {
			defer d.workers.Done()
			defer close(ch)
			c, e := s.accept()
			if e != nil {
				return
			}
			for n := int64(0); ; n++ {
				size := tickPCM(f, n)
				if video {
					size = f.Width * f.Height * 3 / 2
				}
				var b decoderBuffer
				if video && r.PoolVideo {
					b.video = videoPool.get()
					b.data = b.video.data
				} else {
					b.data = make([]byte, size)
				}
				if _, e := io.ReadFull(c, b.data); e != nil {
					frame := RawFrame{videoBuffer: b.video}
					frame.ReleaseVideo()
					return
				}
				if video && r.Live {
					b.arrived = time.Now()
				}
				d.reads[i].Add(1)
				select {
				case ch <- b:
				case <-p.ctx.Done():
					frame := RawFrame{videoBuffer: b.video}
					frame.ReleaseVideo()
					return
				}
			}
		}(sockets[i], ch, i == 0)
	}
	d.workers.Add(1)
	go func() {
		defer d.workers.Done()
		defer close(d.frames)
		watch := r.Live
		paired := false
		fill := liveFill{fps: f.FPSNum / max(1, f.FPSDen)}
		defer fill.close()
		alone := soundAlone{format: f, fill: &fill, at: -1}
		d.alone = &alone
		var frame RawFrame
		defer frame.ReleaseVideo()
		for {
			d.stage.Store(1)
			v, err := d.receive(p, vq, aq, watch && (paired || d.silentOpening), liveVideoStarved)
			if err != nil {
				d.readErr = err
				return
			}
			frame = RawFrame{Video: v.data, videoBuffer: v.video, HeldPicture: v.held}
			stamp := time.Duration(0)
			if r.Live {
				d.stage.Store(2)
				select {
				case picture := <-pts:
					stamp = picture.at
					fill.gap = picture.gap
				case <-p.ctx.Done():
					d.readErr = p.result()
					return
				}
			}
			if alone.filled > 0 {
				alone.filled-- // its time went by with the sound alone
				frame.ReleaseVideo()
				continue
			}
			if r.Live && !paired {
				// Lock sound to picture at the source: sample 0 must be the
				// first picture's source time, whatever each stream's start.
				skip, err := d.alignAudio(p, aq, vq, &alone.pcm, stamp, frameDuration(f))
				if err != nil {
					d.readErr = err
					return
				}
				if skip {
					// Sound starts later: open on the picture that plays with
					// it rather than on silence.
					frame.ReleaseVideo()
					continue
				}
			}
			for len(alone.pcm) < alone.need() {
				d.stage.Store(3)
				b, err := d.receive(p, aq, vq, watch && paired, liveAudioStarved)
				if err != nil {
					d.readErr = err
					return
				}
				alone.pcm = append(alone.pcm, b.data...)
			}
			a := alone.take()
			alone.at = stamp
			paired = !d.silentOpening
			frame.PCM, frame.SourcePTS, frame.SourcePTSValid = a, stamp, r.Live && stamp >= 0
			out := []RawFrame{frame}
			if r.Live {
				at := time.Now()
				if fill.synthetic && !v.arrived.IsZero() {
					at = v.arrived
				}
				out = fill.next(frame, at)
				d.fillSkipped.Store(int64(fill.skipped))
				d.lastPTS.Store(int64(stamp))
			}
			d.stage.Store(4)
			d.assembled.Add(1)
			frame = RawFrame{} // ownership moved to fill or out
			for i, frame := range out {
				select {
				case d.frames <- frame:
				case <-p.ctx.Done():
					for j := i; j < len(out); j++ {
						out[j].ReleaseVideo()
					}
					d.readErr = p.result()
					return
				}
			}
		}
	}()
	// Context cancellation also covers abandoned decoders. Natural EOF can
	// still be drained through Next while the caller owns the decoder.
	context.AfterFunc(p.ctx, func() { _ = d.Close() })
	ok = true
	return d, nil
}

func (d *continuousDecoder) unsupportedHardwareDecode() bool {
	return d.decodeUnsupported.Load() && !d.decodeDeviceFault.Load()
}

func (m *Manager) continuousDecoderArgs(r DecoderRequest, u *url.URL, hardware liveDecodeGraph, videoURL, audioURL string) []string {
	return m.continuousDecoderArgsFor(m.hardware(), r, u, hardware, nil, videoURL, audioURL)
}

func (m *Manager) continuousDecoderArgsFor(st *hardwareState, r DecoderRequest, u *url.URL, hardware liveDecodeGraph, library *libraryDecode, videoURL, audioURL string) []string {
	if st == nil {
		st = m.hardware()
	}
	f := r.Format
	args := []string{"-hide_banner", "-loglevel", "warning", "-nostdin", "-threads", "2", "-filter_threads", "1"}
	args = append(args, inputSafetyArgs(r.InputURL, r.Live)...)
	// Keep decode off the shared CPU on Apple hosts. Frames return to system
	// memory for the compositor; unsupported source codecs retain software decode.
	if r.Live {
		args = append(args, hardware.input...)
	} else if st.hw.Name == AccelVideoToolbox && library == nil && !needsSoftwareFields(r.InputVideo) {
		args = append(args, "-hwaccel", "videotoolbox")
	}
	if r.Live {
		args = append(args, liveDecoderInputArgs(r, u)...)
	}
	if !r.Live && !r.Seeked && r.Offset > 0 {
		args = append(args, "-ss", strconv.FormatFloat(r.Offset.Seconds(), 'f', 6, 64))
	}
	if r.Loop {
		args = append(args, "-stream_loop", "-1")
	}
	if r.Seeked {
		args = append(args, "-probesize", "262144", "-analyzeduration", "500000")
	}
	// Keep the film's shape: a wide or 4:3 source gets bars, never a stretch.
	fitWidth, fitHeight := liveFit(f)
	videoFilter := fmt.Sprintf("scale=w=%s:h=%s,setsar=1,%s:color=black,fps=%d/%d,", fitWidth, fitHeight, livePad("pad", f), f.FPSNum, f.FPSDen)
	if library != nil {
		var input []string
		input, videoFilter = library.args(r)
		args = append(args, input...)
	}
	if r.Live {
		videoFilter = liveVideoJumps(f, liveForwardJump(r, u)) + liveDecoderVideoFilter(f, hardware, r.InputVideo) + ","
	} else if needsSoftwareFields(r.InputVideo) {
		videoFilter = hevcFieldFilter + "," + videoFilter
	}
	audioFilter := "aresample=48000:async=1:first_pts=0"
	if r.Seeked && r.Offset > 0 {
		trim := strconv.FormatFloat(r.Offset.Seconds(), 'f', 6, 64)
		videoFilter = "trim=start=" + trim + "," + videoFilter
		audioFilter = "atrim=start=" + trim + ",asetpts=PTS-STARTPTS," + audioFilter
	}
	if r.Live {
		args = append(args, "-loglevel", "info")
		videoFilter += "showinfo=checksum=0,"
		// Audio keeps its source clock (no first_pts) so the assembler can lock
		// it to the pictures. Report the first resampled PCM block in
		// a known time base, matching the samples sent to the assembler.
		audioFilter = liveAudioJumps(liveForwardJump(r, u)) + "aresample=48000:async=1,asettb=1/48000,ashowinfo"
	}
	videoFilter += fmt.Sprintf("setpts=N*%d/(%d*TB)", f.FPSDen, f.FPSNum)
	videoOut := []string{"-c:v", "rawvideo", "-threads:v", "1"}
	if r.Live {
		// Every filtered picture (each with its showinfo stamp) is written
		// exactly once: ffmpeg's default constant-rate output dropped about
		// one picture in a hundred, leaving stamps without pictures.
		videoOut = append(videoOut, "-fps_mode", "passthrough")
	}
	pixFmt := f.PixelFormat
	if pixFmt == "" {
		pixFmt = "yuv420p"
	}
	args = append(args, "-i", r.InputURL, "-map", "0:v:0", "-vf", videoFilter, "-pix_fmt", pixFmt)
	args = append(args, videoOut...)
	args = append(args, "-f", "rawvideo", videoURL, "-map", fmt.Sprintf("0:a:%d", max(r.AudioIndex, 0)), "-af", audioFilter, "-c:a", "pcm_s16le", "-ar", "48000", "-ac", "2", "-f", "s16le", audioURL)
	return args
}

// A codec change on a live PID (AAC to AC3, or a new video codec) leaves the
// decoder chosen at open feeding undecodable packets: the other elementary
// stream keeps arriving while this one stops. ffmpeg neither exits nor
// recovers, so the output would go silent (or frozen) for many seconds.
// Waiting this long with the other queue this full means the input changed, if
// the other stream goes on arriving. What was queued before says nothing: when
// everything stops, the wait is the provider's.
const (
	liveStarvedAfter    = 600 * time.Millisecond
	liveStarvedPoll     = liveStarvedAfter / 6
	liveQuietAfter      = 300 * time.Millisecond // without a new buffer the other stream has stopped too
	liveFullOut         = 2 * liveStarvedAfter   // a full picture that went in has come out by then
	livePicturesIn      = 3                      // pictures that go in and don't come out; fewer can be on their way
	liveInterleaveTicks = 5 * 60                 // five seconds at 60 pictures/s, including repeats
	liveKeptMax         = 16                     // buffers, and
	liveKeptBytes       = 32 << 20               // bytes taken out of a full queue
	liveKeptSound       = 60 * 48000 * 4         // bytes of sound kept for a picture that is away
	liveSoundAlone      = 3 * time.Second        // the picture may only be late: until then the reserve covers it
	liveVideoStarved    = 16                     // audio ticks queued while no picture arrives (~0.5 s)
	liveAudioStarved    = 6                      // pictures queued while no audio arrives
)

// receive takes the next buffer from ch. With watch set it reports
// ErrInputChanged when ch stays empty while other holds at least starved
// buffers and goes on arriving, for liveStarvedAfter altogether. While pictures
// are waited for and none goes into the decoder, nothing has changed: the
// provider sends none, and its sound is kept for when they come. ffmpeg fills
// what is missing with the last picture. After liveSoundAlone the sound goes on with
// that picture meanwhile. It reports PictureBackError when pictures go
// in again, from a full one on, and none comes out, and when the input was stopped
// because the picture's time began anew: ffmpeg closes such a step in the picture
// alone, and the sound would run beside it from then on.
func (d *continuousDecoder) receive(p *continuousProcess, ch, other chan decoderBuffer, watch bool, starved int) (decoderBuffer, error) {
	self, stream := 0, 1 // waiting for pictures; sound is the other stream
	if starved != liveVideoStarved {
		self, stream = 1, 0
	}
	if kept := d.kept[self]; len(kept) > 0 {
		b := kept[0]
		if self == 0 {
			if b.data == nil {
				d.sincePicture++
				for i, next := range kept[1:] {
					if next.data == nil {
						continue
					}
					b = next
					if d.sincePicture <= i+1 && d.alone.fill != nil && d.alone.fill.prev.Video != nil {
						prev := d.alone.fill.prev
						b = decoderBuffer{data: prev.Video, video: prev.videoBuffer}
					}
					b.held = true
					RawFrame{videoBuffer: b.video}.RetainVideo()
					break
				}
			} else {
				d.sincePicture = 0
			}
			d.releaseInterleave(len(kept)-1, len(b.data))
		}
		kept[0] = decoderBuffer{}
		d.kept[self] = kept[1:]
		return b, nil
	}
	select {
	case b, open := <-ch:
		if !open {
			return decoderBuffer{}, p.result()
		}
		return b, nil
	default:
	}
	var pictures chan decoderBuffer
	if self == 1 && d.liveInput && len(d.kept[0]) < liveInterleaveTicks {
		pictures = other
	}
	var poll <-chan time.Time
	var wait starvation
	if watch {
		t := time.NewTicker(liveStarvedPoll)
		defer t.Stop()
		poll = t.C
		wait = d.beginStarvation(int64(stream))
		defer d.waitingSince.Store(0)
		defer d.queuedSince.Store(0)
		defer d.flowing.Store(0)
		defer d.awaySince.Store(0)
	}
	for {
		var out chan RawFrame
		var next RawFrame
		// Until the first pair, kept audio still belongs behind any
		// partial tick in pendingSound. Only joinOpeningSound may take it.
		if self == 0 && wait.away && wait.flow >= liveSoundAlone && d.alone != nil && !d.silentOpening {
			if next, d.kept[1] = d.alone.next(d.kept[1]); next.Video != nil {
				out = d.frames
			}
		}
		select {
		case picture, open := <-pictures:
			if !open || !d.keepAhead(picture) {
				pictures = nil
			}
		case out <- next:
			d.alone.sent()
			continue
		case b, open := <-ch:
			next.ReleaseVideo()
			if !open {
				return decoderBuffer{}, p.result()
			}
			return b, nil
		case <-p.ctx.Done():
			next.ReleaseVideo()
			return decoderBuffer{}, p.result()
		case now := <-poll:
			next.ReleaseVideo()
			in := int64(livePicturesIn)
			var n PictureCount
			ok := false
			if d.picturesIn != nil {
				n, ok = d.picturesIn()
			}
			if ok && n.Anew != 0 {
				if wait.stopped++; wait.stopped > 1 {
					return decoderBuffer{}, PictureBackError{n.Anew}
				}
				continue // the last ones may still come out
			}
			if self == 0 && wait.counted {
				if ok {
					in = n.All - wait.pictures.All
				}
				// An input that marks no full pictures is taken as it comes. A
				// single picture shows only when the next one follows.
				if wait.away && (!ok || in >= livePicturesIn && (n.Full != wait.pictures.Full || n.Full == 0)) {
					if wait.fullIn.IsZero() {
						wait.fullIn = now
					}
					if !ok || now.Sub(wait.fullIn) >= liveFullOut {
						return decoderBuffer{}, PictureBackError{n.Anew}
					}
				}
			}
			away := wait.away || in < livePicturesIn
			if away {
				// Its sound must not keep ffmpeg from reading on to the picture.
				d.keepSound(other)
			}
			arriving := d.arriving(&wait, stream, other, now)
			if away {
				if wait.away = wait.away || wait.flow >= liveStarvedAfter; wait.away {
					d.awaySince.CompareAndSwap(0, now.Add(-wait.flow).UnixNano())
				}
				arriving = false
			}
			if !arriving {
				d.flowing.Store(0)
				d.queuedSince.Store(0)
				continue
			}
			d.flowing.Store(int64(wait.flow))
			queued := len(other) + len(d.kept[stream])
			if queued < min(starved, cap(other)) {
				d.queuedSince.Store(0)
			} else {
				d.queuedSince.CompareAndSwap(0, now.UnixNano())
			}
			if queued < starved {
				wait.full = time.Time{}
				continue
			}
			if wait.full.IsZero() {
				wait.full = now
			}
			if now.Sub(wait.full) >= liveStarvedAfter && wait.flow >= liveStarvedAfter {
				d.videoStarved.Store(self == 0)
				return decoderBuffer{}, ErrInputChanged
			}
		}
	}
}

// starvation is one wait for a stream while the other may go on.
type starvation struct {
	full     time.Time     // since when the other queue is full enough
	reads    int64         // the other stream's buffers when last looked
	grew     time.Time     // when it last had more
	flow     time.Duration // how long it has been arriving, without its pauses
	pictures PictureCount  // what had gone in when it began
	counted  bool
	away     bool      // sound alone has come for long enough
	fullIn   time.Time // since when a full picture is in again
	stopped  int       // how often the input was seen stopped
}

func (d *continuousDecoder) beginStarvation(other int64) starvation {
	now := time.Now()
	w := starvation{grew: now, reads: d.reads[other].Load()}
	if d.picturesIn != nil {
		w.pictures, w.counted = d.picturesIn()
	}
	d.otherStream.Store(other)
	d.otherAtWait.Store(w.reads)
	d.errorsAtWait.Store(d.errorLines.Load())
	d.waitingSince.Store(now.UnixNano())
	return w
}

// arriving reports that the stream that isn't waited for goes on arriving, and
// adds up how long it has. A full queue stops its reader, so one buffer is taken
// out for the next; where there is no room for that, it counts as arriving.
func (d *continuousDecoder) arriving(w *starvation, stream int, other chan decoderBuffer, now time.Time) bool {
	full := len(other) == cap(other)
	if reads := d.reads[stream].Load(); reads != w.reads || full && !d.keep(stream, other) {
		w.reads, w.grew = reads, now
		w.flow += liveStarvedPoll
	}
	return now.Sub(w.grew) <= liveQuietAfter
}

// keep moves one buffer out of a full queue. The next receive for that stream takes
// it first.
func (d *continuousDecoder) keep(stream int, queue chan decoderBuffer) bool {
	kept := d.kept[stream]
	if len(kept) >= liveKeptMax || len(kept) > 0 && (kept[0].data == nil || (len(kept)+1)*len(kept[0].data) > liveKeptBytes) {
		return false
	}
	select {
	case b, open := <-queue:
		if open {
			d.kept[stream] = append(kept, b)
		}
	default:
	}
	return true
}

// FFmpeg writes both sockets from the same transport. A picture queue
// left full while waiting for sound stops it reading the next audio PES.
// Charge extra slots to the common raw budget, at most 128 MiB here.
// If a large picture cannot fit, repeat a neighbour for that tick only.
func (d *continuousDecoder) keepAhead(b decoderBuffer) bool {
	kept := d.kept[0]
	size := len(b.data)
	slots := liveKeptBytes / max(1, size)
	if len(kept) >= slots+len(d.interleave) && (len(kept)+1)*size <= 128<<20 {
		if n, release := ReserveRawLookahead(d.alone.format, 0, 1); n != 0 {
			d.interleave = append(d.interleave, release)
		}
	}
	if len(kept) > 0 && len(kept) >= max(1, slots+len(d.interleave)) {
		// Preserve both endpoints. Removing the middle of the
		// shortest span spreads retained pictures across the wait.
		count, span, at := 0, len(kept)+2, 0
		prev, mid := -1, -1
		for i := 0; i <= len(kept); i++ {
			if i < len(kept) {
				if kept[i].data == nil {
					continue
				}
				count++
			}
			if prev >= 0 && i-prev < span {
				span, at = i-prev, mid
			}
			prev, mid = mid, i
		}
		if count >= max(1, slots+len(d.interleave)) {
			old := RawFrame{videoBuffer: kept[at].video}
			old.ReleaseVideo()
			kept[at] = decoderBuffer{}
		}
	}
	d.kept[0] = append(kept, b)
	return len(d.kept[0]) < liveInterleaveTicks
}

func (d *continuousDecoder) releaseInterleave(left, size int) {
	need := max(0, left-liveKeptBytes/max(1, size))
	for len(d.interleave) > need {
		last := len(d.interleave) - 1
		d.interleave[last]()
		d.interleave[last] = nil
		d.interleave = d.interleave[:last]
	}
}

// keepSound takes all waiting sound out of its queue and keeps it for the picture. After
// more than liveKeptSound no picture can go on with it: its time begins anew.
func (d *continuousDecoder) keepSound(queue chan decoderBuffer) {
	kept, n := d.kept[1], 0
	for range len(queue) {
		if b, open := <-queue; open {
			kept = append(kept, b)
		}
	}
	for _, b := range kept {
		n += len(b.data)
	}
	if n > liveKeptSound {
		kept = nil
	}
	d.kept[1] = kept
}

// soundAlone joins sound and picture, and goes on with the sound and the last picture
// while no other comes. ffmpeg fills that time in the picture when one comes again:
// as many are left out then.
type soundAlone struct {
	format RawFormat
	fill   *liveFill
	pcm    []byte        // sound that waits for its picture
	ticks  int64         // joined so far
	at     time.Duration // the last picture's source time
	filled int           // ticks that had no picture of their own
}

func (s *soundAlone) need() int { return tickPCM(s.format, s.ticks) }

func (s *soundAlone) take() []byte {
	n := s.need()
	out := append([]byte(nil), s.pcm[:n]...)
	s.pcm = s.pcm[n:]
	s.ticks++
	return out
}

// next is the next tick with the last picture, without Video if there is none. It takes
// what it needs out of kept. The caller releases it unless it is sent.
func (s *soundAlone) next(kept []decoderBuffer) (RawFrame, []decoderBuffer) {
	if len(s.fill.pending) > 0 {
		return s.fill.pending[0].RetainVideo(), kept // came before
	}
	for len(s.pcm) < s.need() && len(kept) > 0 {
		s.pcm = append(s.pcm, kept[0].data...)
		kept[0] = decoderBuffer{}
		kept = kept[1:]
	}
	if len(s.pcm) < s.need() || s.at < 0 {
		return RawFrame{}, kept
	}
	frame := s.fill.prev.RetainVideo()
	frame.HeldPicture = true
	frame.PCM = append([]byte(nil), s.pcm[:s.need()]...)
	frame.SourcePTS, frame.SourcePTSValid = s.at+frameDuration(s.format), true
	return frame, kept
}

// sent notes that the reader took what next gave.
func (s *soundAlone) sent() {
	if len(s.fill.pending) > 0 {
		s.fill.pending[0].ReleaseVideo()
		s.fill.pending = s.fill.pending[1:]
		return
	}
	s.take()
	s.at += frameDuration(s.format)
	s.filled++
}

// Live inputs keep their source clock (-copyts) so a reopened input can
// recognise media it already aired. A provider clock jump or reset must not
// reach fps or aresample on that clock: they would fill a +5000 s jump with
// hours of repeated pictures and silence, and drop everything after a reset.
// Each stream continues its own timeline across a backwards step or a forward
// gap over 10 s (ffmpeg's dts_delta_threshold). Compare missing media,
// excluding the normal picture or audio packet interval. Otherwise a
// shared loss near 10 s can close only in video and leave sound 10 s late.
// Shorter forward gaps are
// packet loss and stay, so fps and aresample keep pictures and sound in sync.
//
// A forward step that only one stream takes (pictures lost, sound intact)
// must stay filled: closing it on that stream alone would shift sound
// against picture for the rest of the session. A lost playlist segment
// gaps both streams and is skipped whole by the assembler (liveFill).
func liveAudioJumps(forward float64) string {
	return fmt.Sprintf("asetpts='if(eq(N,0),PTS,if(gt((PTS-PREV_INPTS)*TB-NB_SAMPLES/SR,%g)+lt((PTS-PREV_INPTS)*TB,-0.5),PREV_OUTPTS+NB_SAMPLES/(SR*TB),PREV_OUTPTS+PTS-PREV_INPTS))',", forward)
}

type livePictureStamp struct {
	at, gap time.Duration
}

// The fps filter gives inserted copies regular timestamps, just like
// genuine still pictures. Report only holes before fps, where setpts
// already measures them. AVExpr print emits a decimal on stderr.
// Use negative seconds to distinguish the report from progress. Missing
// or interleaved reports safely keep the pictures.
func liveVideoGap(line string) time.Duration {
	if strings.HasPrefix(line, "[Eval @ ") {
		_, line, _ = strings.Cut(line, "] ")
	}
	if !strings.HasPrefix(line, "-") {
		return 0
	}
	seconds, err := strconv.ParseFloat(line, 64)
	if err != nil || seconds >= -5 || seconds < -10 {
		return 0
	}
	return time.Duration(-seconds * float64(time.Second))
}

func liveVideoJumps(f RawFormat, forward float64) string {
	// setpts runs before deinterlacing and output rate conversion. FRAME_RATE
	// belongs to the decoded source, including when the probe had no rate.
	// Keep the output interval as a fallback for inputs with no declared rate.
	period := fmt.Sprintf("if(gt(FRAME_RATE,0),1/FRAME_RATE,%d/%d)", f.FPSDen, f.FPSNum)
	return fmt.Sprintf("setpts='if(eq(N,0),PTS,st(0,(PTS-PREV_INPTS)*TB-%[2]s);if(gt(PTS-PREV_INPTS,round((%[1]g+%[2]s)/TB))+lt((PTS-PREV_INPTS)*TB,-0.5),PREV_OUTPTS+%[2]s/TB,if(gt(ld(0),5),print(-ld(0)));PREV_OUTPTS+PTS-PREV_INPTS))',", forward, period)
}

// liveForwardJump is the forward timestamp step a live input closes rather
// than fills: ffmpeg's dts_delta_threshold.
func liveForwardJump(DecoderRequest, *url.URL) float64 { return 10 }

func liveHLS(r DecoderRequest, u *url.URL) bool {
	return r.InputFormat == "hls" || (r.InputFormat == "" && strings.HasSuffix(strings.ToLower(u.Path), ".m3u8"))
}

// liveDecoderInputArgs are the input options of a live provider decoder.
// The loopback relay owns provider connections; ffmpeg resumes a dropped
// relay read in-process and bounds a read that never returns. Tapped streams
// hold open across bursty provider gaps (up to 8 s) and quiet-socket holds
// (up to 20 s), so non-HLS loopback reads match the relay's 30 s I/O bound
// instead of timing out mid-gap and sending a Range reconnect. Damaged
// pictures keep libavcodec's error concealment: dropping corrupt packets
// measured no better and lost whole GOPs on packet loss.
func liveDecoderInputArgs(r DecoderRequest, u *url.URL) []string {
	// The tune's probe already analysed these bytes, and they are still in the
	// relay's buffer: a live decoder must not wait out ffmpeg's default five
	// seconds (or any long bound) of real-time media again before decoding.
	args := []string{"-copyts", "-fflags", "+genpts", "-probesize", "5000000", "-analyzeduration", "1000000"}
	if u.Scheme == "http" {
		rwTimeout := "30000000"
		if liveHLS(r, u) {
			rwTimeout = "5000000"
		}
		args = append(args, "-rw_timeout", rwTimeout, "-reconnect", "1", "-reconnect_streamed", "1", "-reconnect_on_network_error", "1", "-reconnect_delay_max", "2")
	}
	switch {
	case liveHLS(r, u):
		start := "-1"
		if r.ReserveStart {
			start = "0"
		} else if r.PrimeLive {
			start = "-4"
		}
		args = append(args, "-f", "hls", "-live_start_index", start)
	case r.InputFormat == "mpegts":
		// Keep stream identity across PMT version bumps that add or drop
		// unrelated PIDs; a real codec change is caught by starvation.
		args = append(args, "-merge_pmt_versions", "1")
	}
	return args
}

func (d *continuousDecoder) Next(ctx context.Context) (RawFrame, error) {
	select {
	case <-ctx.Done():
		return RawFrame{}, ctx.Err()
	case <-d.hardwareFault:
		return RawFrame{}, errLiveHardware
	case <-d.ctx.Done():
		return RawFrame{}, d.ctx.Err()
	default:
	}
	select {
	case <-ctx.Done():
		return RawFrame{}, ctx.Err()
	case <-d.hardwareFault:
		return RawFrame{}, errLiveHardware
	case <-d.ctx.Done():
		return RawFrame{}, d.ctx.Err()
	case f, ok := <-d.frames:
		if !ok {
			return RawFrame{}, d.readErr
		}
		if d.took != nil {
			d.took()
		}
		return f, nil
	}
}
func (d *continuousDecoder) Close() error {
	d.closeOnce.Do(func() {
		d.continuousProcess.close()
		d.workers.Wait()
		d.videoPool.close()
		for _, b := range d.kept[0] {
			frame := RawFrame{videoBuffer: b.video}
			frame.ReleaseVideo()
		}
		for b := range d.vq {
			frame := RawFrame{videoBuffer: b.video}
			frame.ReleaseVideo()
		}
		for range d.aq {
		}
		for frame := range d.frames {
			frame.ReleaseVideo()
		}
		d.releaseInterleave(0, 0)
		d.releaseLookahead()
	})
	return nil
}

// Diagnostics reports bounded decoder progress without exposing the input URL.
func (d *continuousDecoder) Diagnostics() string {
	return fmt.Sprintf("videoBackend=%s videoFrames=%d audioTicks=%d assembled=%d ptsLines=%d stage=%d ptsQ=%d vq=%d aq=%d queued=%d fillSkipped=%d lastPTS=%s exited=%t stderr=%s",
		d.videoRoute.Name, d.reads[0].Load(), d.reads[1].Load(), d.assembled.Load(), d.ptsLines.Load(), d.stage.Load(), len(d.ptsQ), len(d.vq), len(d.aq), len(d.frames),
		d.fillSkipped.Load(), time.Duration(d.lastPTS.Load()), d.processExited(), d.stderr.String())
}

// logStamp is one timestamp out of ffmpeg's log, in ticks of its filter's time
// base; negative for a picture or sound block without one.
type logStamp struct {
	ticks int64
	sound bool
}

// liveLogStamps reads the stamps of showinfo and ashowinfo in one line of
// ffmpeg's log. ffmpeg writes a line in pieces, and its picture and sound
// filters run on two threads: a stamp can stand inside a line the other filter
// (or a warning) began, without a name of its own. Each stamp is one piece, so
// what follows it tells whose it is. A picture's stamp that is missed leaves a
// picture waiting for good: after ten the decoder stands still.
func liveLogStamps(line string) []logStamp {
	var stamps []logStamp
	for {
		head, tail, ok := strings.Cut(line, " pts:")
		if !ok {
			return stamps
		}
		line = tail
		number := strings.TrimRight(head, "0123456789")
		fields := strings.Fields(tail[:min(len(tail), 160)])
		if len(number) == len(head) || !strings.HasSuffix(strings.TrimRight(number, " "), "n:") ||
			len(fields) < 2 || !strings.HasPrefix(fields[1], "pts_time:") {
			continue
		}
		stamp := logStamp{ticks: -1}
		// Up to 6.0 ffmpeg has the place in the file (pos:) before the format.
		if i := slices.IndexFunc(fields, func(field string) bool { return strings.HasPrefix(field, "fmt:") }); i > 0 && i+1 < len(fields) {
			stamp.sound = strings.HasPrefix(fields[i+1], "channel")
		}
		if ticks, err := strconv.ParseInt(fields[0], 10, 64); err == nil && ticks >= 0 {
			stamp.ticks = ticks
		}
		stamps = append(stamps, stamp)
	}
}

// at is the stamp's time for a tick of num/den seconds, or -1.
func (s logStamp) at(num, den int) time.Duration {
	// FFmpeg prints pts_time with limited significant digits, which can
	// round away whole ticks on channels with a long-running source clock.
	ns := float64(s.ticks) * float64(time.Second) * float64(num) / float64(den)
	if s.ticks < 0 || ns >= float64(math.MaxInt64) {
		return -1
	}
	return time.Duration(math.Round(ns))
}

// liveFill skips media a live input never had. When both streams lose the
// same span (a provider segment that failed), ffmpeg fills it on each stream
// independently: repeated pictures from fps, digital silence from aresample.
// Played, that is a held picture and silence; skipping it whole (picture and
// sound of every filled tick together) keeps them in sync and the viewer's
// picture moving, spending reserve instead. Filler arrives as a burst, faster
// than real time; a genuinely still and silent programme arrives at real
// time and is kept.
type liveFill struct {
	fps       int
	prev      RawFrame
	pending   []RawFrame
	since     time.Time
	skipping  bool
	last      time.Time
	afterGap  int
	gap       time.Duration
	missing   int
	synthetic bool // opening silence supplied here, not by the decoder
	skipped   int
}

func (l *liveFill) next(frame RawFrame, now time.Time) []RawFrame {
	// Silence we made while waiting for the first samples says nothing
	// about missing source media. That wait also bunches genuine pictures.
	paced := now.Sub(l.last) >= 4*time.Second/(5*time.Duration(max(1, l.fps)))
	// With no source audio, require a decoder pause longer than even
	// our five-second sound catch-up budget. Decoder reordering and
	// filter queues may release several distinct pre-gap frames first.
	// Keep them all. Look for one run of duplicates in the first
	// second of pictures, and stop on a change or normal pacing.
	if l.synthetic && !l.last.IsZero() && now.Sub(l.last) > 5*time.Second {
		l.afterGap = l.fps
		l.missing = 0
	} else if !l.synthetic || paced {
		l.afterGap = 0
	}
	l.last = now
	if l.gap > 0 && l.afterGap > 0 {
		l.missing = int(math.Round(l.gap.Seconds() * float64(l.fps)))
	}
	l.gap = 0
	filler := (!l.synthetic || l.afterGap > 0 && l.missing > 0) && l.prev.Video != nil && silentPCM(frame.PCM) && bytes.Equal(frame.Video, l.prev.Video)
	if l.synthetic && filler {
		l.missing--
	}
	if l.afterGap > 0 && !filler {
		if l.skipping || len(l.pending) > 0 {
			l.afterGap = 0
		} else {
			l.afterGap--
		}
	}
	if filler {
		// Identical silent ticks still carry their own audio and timestamps.
		frame.SetVideoFrom(l.prev)
	} else {
		l.prev.SetVideoFrom(frame)
	}
	if !filler || l.skipping && paced {
		l.skipping = false
		out := append(l.pending, frame)
		l.pending = nil
		return out
	}
	if l.skipping {
		frame.ReleaseVideo()
		l.skipped++
		return nil
	}
	if len(l.pending) == 0 {
		l.since = now
	}
	l.pending = append(l.pending, frame)
	run := max(1, l.fps/2)
	if len(l.pending) < run {
		return nil
	}
	// Half a second of filler: skip it if it came clearly faster than it
	// would play (a quarter faster; real-time media arrives at 1x).
	if now.Sub(l.since)*5 < time.Duration(len(l.pending))*time.Second*4/time.Duration(max(1, l.fps)) {
		l.skipping = true
		l.skipped += len(l.pending)
		for i := range l.pending {
			l.pending[i].ReleaseVideo()
		}
		l.pending = nil
		return nil
	}
	out := l.pending
	l.pending = nil
	return out
}

func (l *liveFill) close() {
	l.prev.ReleaseVideo()
	for i := range l.pending {
		l.pending[i].ReleaseVideo()
	}
}

func silentPCM(pcm []byte) bool {
	for _, b := range pcm {
		if b != 0 {
			return false
		}
	}
	return len(pcm) > 0
}

// liveAlignLimit bounds the opening correction; a larger start offset is a
// broken stream, not an A/V start difference.
const liveAlignLimit = 2 * time.Second

// alignAudio trims or pads the opening sound so its first sample plays with
// the first picture: the source's own A/V offset, kept to the sample.
func (d *continuousDecoder) alignAudio(p *continuousProcess, aq, vq chan decoderBuffer, pcm *[]byte, video, frame time.Duration) (bool, error) {
	// A declared track can stay empty forever. The picture queue can
	// fill before FFmpeg reaches sound, so release it after one normal
	// starvation interval. Keep trying for a real first tick on every
	// picture, and align that tick to the picture now being shown.
	if !d.silentOpening && len(*pcm) == 0 {
		d.firstVideo = video
	}
	for len(*pcm) == 0 {
		if d.silentOpening {
			d.joinOpeningSound(p.ctx, aq, pcm, video)
			if d.alone.fill != nil {
				d.alone.fill.synthetic = d.silentOpening
			}
			return false, nil
		}
		select {
		case b, ok := <-aq:
			if !ok {
				return false, p.result()
			}
			*pcm = append(*pcm, b.data...)
		case <-p.ctx.Done():
			return false, p.result()
		case <-time.After(liveStarvedAfter):
			// The assembler already holds a picture. Let it air even
			// if nothing follows. The next read watches the input.
			d.silentOpening = true
		}
	}
	for wait := time.Now().Add(250 * time.Millisecond); d.audioStart.Load() < 0 && time.Now().Before(wait); {
		time.Sleep(5 * time.Millisecond)
	}
	audio := d.audioStart.Load()
	if audio < 0 || video < 0 {
		return false, nil
	}
	offset := time.Duration(audio) - video
	if offset > liveAlignLimit || offset < -liveAlignLimit {
		return false, nil
	}
	if offset >= frame {
		return true, nil
	}
	const bytesPerSample = 4 // s16le stereo
	samples := int(math.Round(offset.Seconds()*48000)) * bytesPerSample
	if samples > 0 {
		*pcm = append(make([]byte, samples), *pcm...)
		return false, nil
	}
	for drop := -samples; drop > 0; {
		if len(*pcm) == 0 {
			b, err := d.receive(p, aq, vq, false, 0)
			if err != nil {
				return false, err
			}
			*pcm = append(*pcm, b.data...)
		}
		n := min(drop, len(*pcm))
		*pcm, drop = (*pcm)[n:], drop-n
	}
	return false, nil
}

// joinOpeningSound runs only after pictures have gone on air in silence.
// Test the clocks against the whole decoded interval. A burst may have
// put either stream seconds ahead of the picture currently in hand.
func (d *continuousDecoder) joinOpeningSound(ctx context.Context, aq chan decoderBuffer, pcm *[]byte, video time.Duration) {
	need := d.alone.need()
	audio := time.Duration(d.audioStart.Load())
	if audio < 0 && len(aq)+len(d.kept[1]) != 0 {
		// PCM and its log line arrive independently. Give the latter
		// the ordinary opening allowance without holding any picture.
		if d.stampDeadline.IsZero() {
			d.stampDeadline = time.Now().Add(250 * time.Millisecond)
		}
		if time.Now().Before(d.stampDeadline) {
			*pcm = make([]byte, need)
			return
		}
	}
	newest := max(video, time.Duration(d.newestVideo.Load()))
	var offset int64
	if audio >= 0 && video >= 0 && audio >= d.firstVideo-liveAlignLimit && audio <= newest+liveAlignLimit {
		offset = int64(math.Round((audio-video).Seconds()*48000))*4 + d.trimmedSound
	}
	// A steady stream trailing video cannot catch a moving target.
	// Hold one picture only after two buffers prove sound is flowing.
	// Never discard flowing sound forever. After the one catch-up
	// allowance, join the next complete tick even on a broken clock.
	for offset < int64(need) {
		if offset >= 0 && int64(len(d.pendingSound))+offset >= int64(need) {
			*pcm = append(make([]byte, offset), d.pendingSound...)
			d.pendingSound = nil
			d.silentOpening = false
			return
		}
		if len(d.pendingSound) == 0 || offset >= 0 {
			b, ok := d.openingBuffer(ctx, aq)
			if !ok {
				break
			}
			d.pendingSound = append(d.pendingSound, b.data...)
		}
		if offset < 0 && !d.catchUntil.IsZero() && !time.Now().Before(d.catchUntil) {
			offset = 0
		}
		if offset < 0 {
			n := min(-offset, int64(len(d.pendingSound)))
			d.pendingSound = d.pendingSound[n:]
			d.trimmedSound += n
			offset += n
		}
	}
	*pcm = make([]byte, need)
}

func (d *continuousDecoder) openingBuffer(ctx context.Context, aq chan decoderBuffer) (decoderBuffer, bool) {
	now := time.Now()
	if now.Sub(d.lastSound) >= liveStarvedAfter {
		d.catchUntil = time.Time{}
		d.lastSound = time.Time{}
	}
	var b decoderBuffer
	if len(d.kept[1]) > 0 {
		b = d.kept[1][0]
		d.kept[1][0] = decoderBuffer{}
		d.kept[1] = d.kept[1][1:]
	} else {
		var wait <-chan time.Time
		if len(aq) == 0 {
			left := min(d.catchUntil.Sub(now), liveStarvedAfter-now.Sub(d.lastSound))
			if left <= 0 {
				return b, false
			}
			wait = time.After(left)
		}
		var pictures chan decoderBuffer
		if wait != nil && len(d.kept[0]) < liveInterleaveTicks {
			pictures = d.vq
		}
		for {
			select {
			case next, open := <-aq:
				if !open {
					return b, false
				}
				b = next
			case picture, open := <-pictures:
				if !open || !d.keepAhead(picture) {
					pictures = nil
				}
				continue
			case <-ctx.Done():
				return b, false
			case <-wait:
				return b, false
			}
			break
		}
	}
	if !d.lastSound.IsZero() && d.catchUntil.IsZero() {
		d.catchUntil = time.Now().Add(5 * time.Second) // flowing sound can arrive later than the clock tolerance
	}
	d.lastSound = time.Now()
	return b, true
}

func (d *continuousDecoder) processExited() bool {
	select {
	case <-d.done:
		return true
	default:
		return false
	}
}
