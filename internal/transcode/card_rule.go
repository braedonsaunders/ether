package transcode

import (
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
)

// The rule for graphics cards: a card that is there does all of the work, at every
// start. Nothing is measured first and nothing is remembered from an earlier stream.
// When a run on the card ends with an error, or brings no picture any more, the
// step that failed goes to the processor for this stream only: decoding
// (readerFirst, fallbackDecodeLocked), taking the HDR out (toneStepFailed), or
// everything (hardwareFailover). The next start takes the card again.
//
// What a card can't do at all is no failure: a format that its driver has no
// decoder for (driverHasNoDecoder), a missing encoder or filter, one chip that
// hangs the machine (main10Unsafe), and the owner's number of streams. And a way
// that can give a wrong picture without an error is only taken after a check has
// seen its picture (qsvToneMapKey.unchecked).

// readerFirst reports a run on the card that ended before its first picture and may
// have done so because the card can't read the film. FFmpeg then often names only the
// filter behind the decoder, or no more than "Invalid argument". So decoding goes to
// the processor first and the card still writes, unless FFmpeg names the encoder. If
// that fails as well, everything goes to the processor. The words of a decoder differ
// from driver to driver, so none has to be known here: only a source or a disk that
// failed says that it wasn't the card.
func readerFirst(spec runSpec, args []string, stderr string) bool {
	return !spec.SoftwareDecode && spec.usesHardwarePipeline() && hasHardwareDecode(args) &&
		(looksLikeEncoderFailure(stderr, spec) || !outputWriteFailure(stderr) && !sourceFailed(stderr)) && !namesEncoder(spec, stderr) &&
		missingFilter(stderr) == "" && !namelessFilterMiss(stderr) && !deterministicHeaderFailure(stderr)
}

// sourceFailed reports a run that could not open its source or read on in it. A decoder
// has some of the same words ("Error submitting packet to decoder: Input/output error").
func sourceFailed(stderr string) bool {
	return slices.ContainsFunc(strings.Split(stderr, "\n"), func(line string) bool {
		said := strings.ToLower(line)
		return sourceBroke(line) && !strings.Contains(said, "decod") ||
			slices.ContainsFunc([]string{"error opening input", "error during demuxing", "moov atom not found", "could not find codec parameters", "no such file"}, func(sign string) bool {
				return strings.Contains(said, sign)
			})
	})
}

func namesEncoder(spec runSpec, stderr string) bool {
	encoder, _ := spec.videoEncoder()
	context := "[" + strings.ToLower(encoder) + " @"
	if v := spec.Info.Video(); v != nil && encoder == NormalizeCodec(v.Codec)+"_qsv" {
		context = "\x00" // Intel's decoder has the same name
	}
	return rateControlFailure(spec, stderr) || slices.ContainsFunc(strings.Split(strings.ToLower(stderr), "\n"), func(line string) bool {
		if strings.Contains(line, "before eof") { // "Could not open encoder before EOF": nothing reached it
			return false
		}
		return strings.Contains(line, context) || strings.Contains(line, "encod") && !strings.Contains(line, "decod") ||
			strings.Contains(line, "no capable devices")
	})
}

const (
	toneStepTone  = "hardware tone mapping failed; the processor does this step"
	toneStepScale = "hardware scaling before the tone mapping failed; the processor does this step"
)

// toneStepFailed names the step of a run that ended because the card could not take
// the HDR out of the picture, or could not make it smaller for the processor to do so.
func toneStepFailed(args []string, stderr string) string {
	graph, failed := filterGraph(args), toneStepTone
	var step []string
	switch {
	case hardwareToneGraph(videoPlan{graph: graph, inputArgs: args}):
		step = []string{"tonemap_", "libplacebo", "vulkan", "vk_error", "radv/amdgpu", "opencl", "cl_platform", "hdr tone", "support hdr"}
		if strings.Contains(graph, "tonemap=1") {
			step = append(step, "vpp_qsv")
		}
	case strings.Contains(graph, "scale_vaapi=") && strings.Contains(graph, "tonemapx="):
		step, failed = []string{"scale_vaapi"}, toneStepScale
	default:
		return ""
	}
	// Only errors among the last lines say why the run ended. ffmpeg also prints
	// warnings, and a run may end hours after one for quite another reason.
	lines := strings.Split(strings.TrimSpace(strings.ToLower(stderr)), "\n")
	if slices.ContainsFunc(lines[max(0, len(lines)-toneErrorLines):], func(line string) bool {
		has := func(word string) bool { return strings.Contains(line, word) }
		return slices.ContainsFunc(step, has) &&
			slices.ContainsFunc([]string{"error", "fail", "unable", "cannot", "can't", "could not", "not support", "unsupported", "doesn't support", "invalid", "lost", "impossible", "no matching"}, has)
	}) {
		return failed
	}
	return ""
}

const toneErrorLines = 20

// toneSteps are the steps of a stream's HDR work that the card could not do. The
// processor does them, and the card still decodes and encodes.
type toneSteps struct {
	convert bool // taking the HDR out
	scale   bool // making the picture smaller for the processor
}

// failed is toneStepFailed for a step that the card still has: none is given up twice.
func (t toneSteps) failed(args []string, stderr string) string {
	step := toneStepFailed(args, stderr)
	if step == toneStepTone && t.convert || step == toneStepScale && t.scale {
		return ""
	}
	return step
}

func (t *toneSteps) leaveCard(step string) {
	t.convert, t.scale = true, t.scale || step == toneStepScale
}

// chosenBy reports that every card of this state is one that the settings ask for.
// They may name another family or device than at the last start.
func (st *hardwareState) chosenBy(cfg config.Transcode) bool {
	mode, device := normalizeHWAccelMode(cfg.HWAccel), strings.TrimSpace(cfg.VAAPIDevice)
	return !slices.ContainsFunc(st.devices(), func(card *hardwareState) bool {
		return mode != "auto" && card.hw.Name != mode ||
			device != "" && (card.hw.Name == AccelVAAPI || card.hw.Name == AccelQSV) && card.hw.Device != device
	})
}

// takeCardAgainLocked gives a film that left the card altogether back to it with the
// next jump. A film that the card has failed at two starts in a row stays as it is,
// and so does a single step that went to the processor, so that nobody pays the wait
// of the fallback for each jump.
func (s *Session) takeCardAgainLocked() {
	if s.allOnCardLocked() {
		return
	}
	if s.cardMisses++; s.cardMisses > 1 || s.liveInput || s.copyHeaderRecovery {
		return
	}
	s.forceCPU, s.softwareToneMapOnly = false, false
	s.silentCard, s.cardRetaken, s.cardRetakenAfter = silentCard{}, true, s.runSeq
	clear(s.gpuFailover.failed)
	clear(s.failedRungRoutes)
	clear(s.vaapiRungRetry)
	s.gpuFailover.softwareToneOnly = false
}

func (s *Session) allOnCardLocked() bool {
	return !s.forceCPU && !s.softwareToneMapOnly &&
		len(s.gpuFailover.failed) == 0 && len(s.failedRungRoutes)+len(s.vaapiRungRetry) == 0
}

// cardMadePieceLocked ends a row of misses. Only a piece that the card has made since
// it was taken again says that it works, not that nothing has failed yet.
func (s *Session) cardMadePieceLocked(r *run) {
	if r.hw && r.seq > s.cardRetakenAfter && s.allOnCardLocked() {
		s.cardMisses = 0
	}
}

// roomFirst puts a card whose encoders others already fill behind one with room.
// It is only the order of several cards: a full one is still asked before the
// processor, and its driver answers.
func (m *Manager) roomFirst(cards []*hardwareState, owner hardwareOwner) []*hardwareState {
	gate := m.hwGate
	if runner, ok := m.runner.(hardwareRunner); gate == nil && ok {
		gate = runner.gate
	}
	if gate == nil || len(cards) < 2 {
		return cards
	}
	full := func(st *hardwareState) int {
		device, budget, _ := hardwareCommand(Command{hardwareBackend: st.hw.Name, hardwareDevice: st.hw.Device})
		if budget > 0 && gate.otherLoad(device, Command{hardwareOwner: owner}) >= budget {
			return 1
		}
		return 0
	}
	cards = slices.Clone(cards)
	slices.SortStableFunc(cards, func(a, b *hardwareState) int { return full(a) - full(b) })
	return cards
}
