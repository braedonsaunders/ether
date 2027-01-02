package transcode

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const corruptDecodeFallback = "hardware decode produced corrupt frames; retrying with software decode"
const stalledDecodeFallback = "hardware decode stalled; retrying with software decode"

func (m *Manager) guardDecode(spec *runSpec, release string) {
	if spec.Decision.VideoCopy {
		return
	}
	v := spec.Info.Video()
	if v == nil {
		return
	}
	if spec.SoftwareDecode || spec.Accel.Name != AccelVAAPI || !spec.Features.drmGraphics(spec.Accel).main10Unsafe() {
		return
	}
	// What follows is what one chip can't do. The VCN 3 decoder can hang on a
	// UHD Main10 VOD opening even at offset zero, and takes the machine along.
	// No fallback recovers from that, so software decodes from the start.
	if !spec.LiveInput && isUHDMain10HEVC(v) {
		spec.SoftwareDecode = true
		return
	}
	if spec.Start <= 0 || (NormalizeCodec(v.Codec) != "hevc" && v.Codec != "h264") {
		return
	}
	// A restart inside a transport-stream GOP hands it frames with missing
	// references, which hung it too. FFmpeg's skip_frame=nokey would discard
	// inter frames for the whole run.
	switch NormalizeContainer(strings.ToLower(spec.Info.Container)) {
	case "mpegts", "m2ts", "ts", "mpeg", "hevc", "h264", "hls":
		spec.SoftwareDecode = true
	}
}

func (s runSpec) vaapiLiveOpening() bool {
	return s.LiveInput && s.Accel.Name == AccelVAAPI && s.Start == 0 &&
		(s.LiveKeyframeInput || s.LiveKeyframeOpening && s.Info.Container == "mpegts")
}

func (m *Manager) recordDecodeFallback(log *slog.Logger, spec runSpec, session, release, reason, line string) {
	log.Info("switching to software decode", "session", session, "release", release, "reason", reason, "line", line)
	m.emitTranscodeFallback(session, spec.Accel.Name, "software_decode", reason)
}

// decodeCorruption keeps FFmpeg's last complaint about the decoder. It switches
// nothing: a damaged picture passes, and the card goes on. Only when the run ends
// with an error, or brings no picture any more, does it say which step failed.
// A pipe writer can run before Start returns and must never wait for the process
// or take a session lock.
type decodeCorruption struct {
	last atomic.Pointer[decodeComplaint]
}

type decodeComplaint struct {
	at   time.Time
	line string
}

// complaintCounts is how long before a run's end the decoder can have complained
// for that to be the reason.
const complaintCounts = 10 * time.Second

func newDecodeCorruption() *decodeCorruption { return &decodeCorruption{} }

func (d *decodeCorruption) observe(line string) {
	if corruptHardwareDecodeLine(line) {
		d.last.Store(&decodeComplaint{at: time.Now(), line: line})
	}
}

func (d *decodeCorruption) trigger() string {
	if last := d.last.Load(); last != nil && time.Since(last.at) < complaintCounts {
		return last.line
	}
	return ""
}

func corruptHardwareDecodeLine(line string) bool {
	l := strings.ToLower(line)
	if strings.Contains(l, "error during qsv decoding") &&
		(strings.Contains(l, "gpu hang") || strings.Contains(l, "mfx_err_gpu_hang") || strings.Contains(l, "(-21)")) {
		return true
	}
	if strings.Contains(l, "could not find ref with poc") ||
		strings.Contains(l, "error constructing the frame rps") ||
		strings.Contains(l, "first slice in a frame missing") ||
		undecodableSliceNALU(l) ||
		strings.Contains(l, "hardware accelerator failed") {
		return true
	}
	// Require decode context for surface errors. Scaling and hardware
	// encoding can also fail on a VAAPI surface.
	decoder := strings.Contains(l, "[hevc @") || strings.Contains(l, "[h264 @") || strings.Contains(l, "/hevc @") ||
		strings.Contains(l, "/h264 @") || strings.Contains(l, "vaapi_decode") || strings.Contains(l, "failed to decode")
	return decoder && (strings.Contains(l, "failed to") && strings.Contains(l, "surface") ||
		strings.Contains(l, "failed to issue decode") || strings.Contains(l, "picture decode") ||
		strings.Contains(l, "failed to upload decode") || strings.Contains(l, "failed to upload slices"))
}

// HEVC types 32 and up are parameter sets and SEI, not picture data.
// Software decoders log the same skip for them on live channels.
func undecodableSliceNALU(l string) bool {
	_, rest, ok := strings.Cut(l, "skipping invalid undecodable nalu:")
	if !ok {
		return false
	}
	n, err := strconv.Atoi(strings.TrimSpace(rest))
	return err != nil || n < 32
}

// The watcher calls this once for the current run or its handoff predecessor.
// A predecessor still needs to be stopped, but finish only retries the current run.
func (s *Session) fallbackDecodeLocked(r *run, reason, line string) bool {
	if s.closed || r.finished || r.stopped || r.decodeFallback != "" || (s.cur != r && s.handoff != r) {
		return false
	}
	r.decodeFallback = reason
	if !s.measuredArchive && s.m.tryAlternateDecode(s.hardware(), &s.gpuFailover, r.spec, s.id) {
		return true
	}
	s.softwareDecode = true
	s.m.recordDecodeFallback(s.log, r.spec, s.id, r.releaseID, reason, line)
	return true
}

func hasHardwareDecode(args []string) bool {
	i := slices.Index(args, "-hwaccel")
	return i >= 0 && i+1 < len(args) && args[i+1] != "none"
}

// An owned relay can splice a lower-resolution encode with a new init.
// Scale software-decoded UHD frames early, before upload and encode, to
// reduce downstream work. Full-resolution HEVC decode itself still costs CPU.
func boundLiveSoftwareDecode(spec *runSpec, args []string) bool {
	v := spec.Info.Video()
	if v == nil || NormalizeCodec(v.Codec) != "hevc" || (v.Height < 2160 && v.Width < 3840) ||
		!spec.Decision.EncodesVideo(spec.Info) || hasHardwareDecode(args) {
		return false
	}
	spec.SoftwareDecode = true
	if spec.Decision.MaxHeight > 0 && spec.Decision.MaxHeight <= 720 {
		return false
	}
	spec.Decision.MaxHeight = 720
	spec.Decision.BitrateKbps = min(spec.Decision.BitrateKbps, bitrateCeiling(720, spec.Decision.VideoCodec))
	return true
}

// Locally readable files have no network producer to starve. For network
// inputs use actual delivery when the lease can report it.
type decodeInput struct {
	local bool
	lease interface{ EncoderInputFlowingSince(time.Time) bool }
}

func trackDecodeInput(input string, lease core.EncoderInputLease) decodeInput {
	if isNetworkURL(input) {
		flow, _ := lease.(interface{ EncoderInputFlowingSince(time.Time) bool })
		return decodeInput{lease: flow}
	}
	stat, err := os.Stat(input)
	return decodeInput{local: err == nil && stat.Mode().IsRegular()}
}

// consumedInput tracks completed source writes only: a text-burn preload
// counts as alive while the encoder keeps reading, never on a held write.
type consumedInput struct {
	lease interface{ EncoderInputWroteSince(time.Time) bool }
}

func trackConsumedInput(input string, lease core.EncoderInputLease) consumedInput {
	if !isNetworkURL(input) {
		return consumedInput{}
	}
	wrote, _ := lease.(interface{ EncoderInputWroteSince(time.Time) bool })
	return consumedInput{lease: wrote}
}

func (in consumedInput) flowing(now, started time.Time, timeout time.Duration) bool {
	since := now.Add(-timeout / 2)
	if started.After(since) {
		since = started
	}
	return in.lease != nil && in.lease.EncoderInputWroteSince(since)
}

func (in decodeInput) flowing(now time.Time, timeout time.Duration) bool {
	return in.local || (in.lease != nil && in.lease.EncoderInputFlowingSince(now.Add(-timeout/2)))
}

// A waiting pipe reader distinguishes missing output from backpressure due
// to a slow player. Progressive output cannot restart inside the same response
// once its headers and muxed media have been sent.
type decodePipeReader struct {
	*io.PipeReader
	waitSince atomic.Int64
	started   atomic.Bool
}

func (r *decodePipeReader) Read(p []byte) (int, error) {
	r.waitSince.Store(time.Now().UnixNano())
	n, err := r.PipeReader.Read(p)
	r.waitSince.Store(0)
	if n > 0 {
		r.started.Store(true)
	}
	return n, err
}

func watchHTTPDecode(proc Process, reader *decodePipeReader, corruption *decodeCorruption, input decodeInput, lease any, timeout time.Duration) <-chan string {
	done := make(chan string, 1)
	var tick <-chan time.Time
	var ticker *time.Ticker
	if timeout > 0 {
		ticker = time.NewTicker(min(time.Second, timeout))
		tick = ticker.C
	}
	go func() {
		if ticker != nil {
			defer ticker.Stop()
		}
		clock := inputClock{lease: lease}
		for {
			select {
			case <-proc.Done():
				reason := ""
				if proc.Err() != nil && corruption.trigger() != "" {
					reason = corruptDecodeFallback
				}
				done <- reason
				return
			case now := <-tick:
				since := reader.waitSince.Load()
				if clock.since(now) < timeout || since == 0 || now.Sub(time.Unix(0, since)) < timeout {
					continue
				}
				flowing := input.flowing(now, timeout)
				if !flowing && reader.started.Load() {
					continue
				}
				_ = reader.CloseWithError(errors.New("transcode: HTTP encoder stalled"))
				proc.Stop()
				reason := ""
				if flowing {
					reason = stalledDecodeFallback
				}
				if corruption.trigger() != "" {
					reason = corruptDecodeFallback
				}
				done <- reason
				return
			}
		}
	}()
	return done
}
