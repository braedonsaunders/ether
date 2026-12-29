package transcode

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// hardwareState is an immutable snapshot of detected FFmpeg tools, build
// features, and hardware encoder selection. Manager swaps it atomically so
// live playback sessions keep the state they started with while new sessions
// and status endpoints immediately observe re-detected hardware.
type hardwareState struct {
	ffmpeg                  string
	ffprobe                 string
	doviTool                string
	version                 string
	hw                      core.HWAccel
	configuredEncoderFamily string
	reason                  string
	detectErr               string
	feat                    features
	videoEncoderUnavailable bool
	// pending marks the state of a deferred manager before its first
	// detection: executables only, nothing probed.
	pending bool
	// unsettled marks a result that is good for work now but is detected again
	// at the next start: no graphics card found, the configured one missing, or
	// a test that ended without an answer.
	unsettled      bool
	retryEncoder   bool              // no usable card and at least one unanswered hardware encode
	idleRefresh    bool              // clean saved result missing information added by an update
	encoderAnswers map[string]string // non-nil while an encoder or OpenCL check is open
	alternatives   []*hardwareState
	original       *hardwareState // shared by copies retaining this device snapshot
}

var emptyHardwareState = &hardwareState{
	hw: core.HWAccel{Name: AccelNone},
}

// hardware returns the snapshot new work can use now. Detection and cache
// validation never block a decision, encoder start, or channel tune.
func (m *Manager) hardware() *hardwareState {
	return m.currentHardware()
}

// firstLook is how long a stream waits for a graphics card that is not known yet.
const firstLook = 5 * time.Second

// awaitFirstLook is for the start of a stream only. The first one ever, or one
// after the card was changed, waits for the first look at the hardware, and never
// longer than firstLook after it began. The caller holds no lock.
func (m *Manager) awaitFirstLook(ctx context.Context) {
	if m == nil || m.HardwareDetected() || m.currentHardware().hw.Name != AccelNone {
		return
	}
	began := m.lookBegan.Load()
	if began == 0 {
		return // nobody looks yet
	}
	m.mu.Lock()
	wanted := m.graphicsEnabled(m.cfg)
	m.mu.Unlock()
	left := time.Until(time.Unix(0, began).Add(firstLook))
	if !wanted || left <= 0 {
		return
	}
	limit := time.NewTimer(left)
	defer limit.Stop()
	select {
	case <-m.hwReady:
	case <-limit.C:
	case <-ctx.Done():
	case <-m.stop:
	}
}

// currentHardware is the state as it stands, without waiting for a
// detection: the executables are known from the start, the probed
// features and devices only once the first detection has published.
// Status readers and anything that only runs the executables use it.
func (m *Manager) currentHardware() *hardwareState {
	if m == nil {
		return emptyHardwareState
	}
	if st := m.state.Load(); st != nil {
		return st
	}
	return emptyHardwareState
}

// pendingHardware finds the tools and supplies the plain software route.
func (m *Manager) pendingHardware(f finder, cfg config.Transcode) (*hardwareState, error) {
	ffmpeg, ffprobe, err := f.discover(cfg.FFmpegPath, cfg.FFprobePath)
	if err != nil {
		return nil, err
	}
	doviTool, _ := f.find("dovi_tool", "", filepath.Dir(ffmpeg))
	if err := os.MkdirAll(m.tempDir, 0o755); err != nil {
		return nil, fmt.Errorf("transcode: temp dir: %w", err)
	}
	feat := features{goos: f.goos}
	if cfg.FFmpegPath == "" {
		// Release packages put the pinned Jellyfin FFmpeg in one of
		// these locations. Its software mapper works before any GPU
		// or filter inventory can be probed.
		for _, path := range f.candidates("ffmpeg") {
			if filepath.Clean(path) == filepath.Clean(ffmpeg) {
				feat.filters = map[string]bool{"tonemapx": true, "scale": true}
				break
			}
		}
	}
	return &hardwareState{
		ffmpeg:   ffmpeg,
		ffprobe:  ffprobe,
		doviTool: doviTool,
		hw:       core.HWAccel{Name: AccelNone},
		feat:     feat,
		pending:  true,
	}, nil
}

// StartHardwareDetection joins cache validation and any needed initial probe
// to the manager's background worker. It can be called more than once.
func (m *Manager) StartHardwareDetection() {
	if m == nil || !m.opts.deferDetection && m.opts.hardwareCachePath == "" {
		return
	}
	m.hwStart.Do(func() {
		m.lookBegan.Store(time.Now().UnixNano())
		m.mu.Lock()
		cfg := m.cfg
		// A settings change may already have scheduled the first one.
		if m.hwDetect != nil && m.hwDetect.epoch == 0 {
			verified := m.hardwareKeys.Load()
			m.scheduleHWDetectLocked(false)
			// A matching snapshot was verified before the listener opened.
			// Restoring its separately stored measurements keeps that key.
			if verified != nil {
				m.hardwareKeys.Store(verified)
			}
		}
		m.mu.Unlock()
		if m.opts.hardwareCachePath == "" && !cfg.VideoEncodeBlocked() {
			m.startRTXSetup(m.rtxGOOS, false)
		}
	})
}

// HardwareDetected reports whether the first hardware detection has
// finished, so work that needs its result will not wait.
func (m *Manager) HardwareDetected() bool {
	if m == nil || m.hwReady == nil {
		return true
	}
	select {
	case <-m.hwReady:
		return true
	default:
		return false
	}
}

func (m *Manager) markHardwareReady() {
	m.hwReadyOnce.Do(func() { close(m.hwReady) })
}

func (st *hardwareState) devices() []*hardwareState {
	return append([]*hardwareState{st}, st.alternatives...)
}

func (st *hardwareState) close() {
	st.closeExcept()
}

// closeExcept shuts down background caches owned by st unless they are still
// shared with one of keep (for example, after failedLiveDetectionState carries
// forward the previous caches onto a new snapshot).
func (st *hardwareState) closeExcept(keep ...*hardwareState) {
	if st == nil {
		return
	}
	for _, other := range st.alternatives {
		other.closeExcept(keep...)
	}
	var retained []*hardwareState
	for _, k := range keep {
		if k != nil {
			retained = append(retained, k.devices()...)
		}
	}
	decodeCache, closeDecode := st.feat.decode.(*decodeProbeCache)
	for _, k := range retained {
		if k == nil {
			continue
		}
		if closeDecode {
			if kDecode, ok := k.feat.decode.(*decodeProbeCache); ok && kDecode == decodeCache {
				closeDecode = false
			}
		}
	}
	if closeDecode {
		decodeCache.close()
	}
}

func normalizeHWAccelMode(mode string) string {
	mode = strings.ToLower(strings.TrimSpace(mode))
	switch mode {
	case "":
		return "auto"
	case "cpu", "software":
		return AccelNone
	default:
		return mode
	}
}

func (m *Manager) graphicsEnabled(cfg config.Transcode) bool {
	return m.opts.detectHW && !cfg.VideoEncodeBlocked() && normalizeHWAccelMode(cfg.HWAccel) != AccelNone
}

func (f features) withoutHardwareFilters() features {
	f.softwareToneMapOnly = true
	f.decode, f.openCL, f.qsvToneMap, f.vaapiToneMap, f.vaapiVulkan = nil, nil, nil, nil, nil
	f.hwaccels, f.drm = nil, nil
	f.cudaP010ToneMap, f.scaleVTFormat, f.vppQSVTonemap = false, false, false
	return f
}

func hwConfigChanged(prev, next config.Transcode) bool {
	return normalizeHWAccelMode(prev.HWAccel) != normalizeHWAccelMode(next.HWAccel) ||
		strings.TrimSpace(prev.VAAPIDevice) != strings.TrimSpace(next.VAAPIDevice) ||
		strings.TrimSpace(prev.FFmpegPath) != strings.TrimSpace(next.FFmpegPath) ||
		strings.TrimSpace(prev.FFprobePath) != strings.TrimSpace(next.FFprobePath) ||
		prev.VideoEncodeBlocked() != next.VideoEncodeBlocked()
}

// hwDetectWorker serializes background hardware re-detection triggered by
// UpdateConfig or RetestHardware. Newer requests cancel any in-flight probe;
// no locks are held across FFmpeg invocations.
type hwDetectWorker struct {
	done             chan struct{}
	ctx              context.Context
	cancel           context.CancelFunc
	wake             chan struct{}
	attempt          context.CancelFunc
	epoch            uint64
	doneEpoch        uint64
	repeatEpoch      uint64 // detects once more what changed during the run before
	playNow          chan struct{}
	hurried          bool // playNow was closed for this attempt, guarded by m.mu
	lastPlayCheck    time.Time
	quietEpoch       uint64 // confirms a result found beside viewers, and waits for quiet
	confirmQuiet     bool   // such a run is due
	quietUntil       time.Time
	forceDecodeEpoch uint64
	startupInputs    hardwareInputKeys
	startupConfig    config.Transcode
	savedCompatible  string
	savedKey         string
	savedRevision    uint64
}

func (m *Manager) startHWDetectWorker(saved, checked hardwareInputKeys, cfg config.Transcode) {
	ctx, cancel := context.WithCancel(context.Background())
	w := &hwDetectWorker{
		done:            make(chan struct{}),
		ctx:             ctx,
		cancel:          cancel,
		wake:            make(chan struct{}, 1),
		startupInputs:   checked,
		startupConfig:   cfg,
		savedKey:        saved.full,
		savedCompatible: saved.compatible,
	}
	m.hwDetect = w
	m.wg.Add(1)
	go m.runHWDetect(w)
}

func (m *Manager) scheduleHWDetectLocked(forceDecode bool) bool {
	if m.closed || m.hwDetect == nil {
		return false
	}
	w := m.hwDetect
	w.epoch++
	w.playNow = make(chan struct{})
	w.hurried = w.hurried && m.detecting.Load()
	if w.hurried {
		close(w.playNow)
	}
	if keys := m.hardwareKeys.Load(); keys != nil {
		m.hardwareKeys.Store(&hardwareInputKeys{compatible: keys.compatible})
	}
	if forceDecode {
		w.forceDecodeEpoch = w.epoch
	}
	m.detecting.Store(true)
	if w.attempt != nil {
		w.attempt()
	}
	select {
	case w.wake <- struct{}{}:
	default:
	}
	return true
}

// processorOnly is st without any card.
func (st *hardwareState) processorOnly() *hardwareState {
	return &hardwareState{ffmpeg: st.ffmpeg, ffprobe: st.ffprobe, doviTool: st.doviTool, version: st.version,
		hw: core.HWAccel{Name: AccelNone, Encoders: st.feat.processorEncoders()}, feat: st.feat.withoutHardwareFilters(), pending: true}
}

// Only the state and its published facts change here. The existing playback
// keeps its encoder snapshot and follows its ordinary fallback path.
func (m *Manager) invalidateHardwareFactsLocked() {
	m.hardwareKeys.Store(nil)
	st := m.currentHardware()
	if st.hw.Name == "" || st.hw.Name == AccelNone {
		return
	}
	m.state.Store(st.processorOnly())
	m.retired = append(m.retired, st)
}

// Keep the first discovery wait. Later conversions only wake the worker:
// even the pauses between its commands exceed one second beside viewers.
func (m *Manager) prepareEncoder(ctx context.Context, encode bool) {
	m.awaitFirstLook(ctx)
	if !encode || !m.currentHardware().retryEncoder {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	w := m.hwDetect
	if m.closed || w == nil || w.epoch == 0 || !m.currentHardware().retryEncoder {
		return
	}
	if !m.detecting.Load() {
		if time.Since(w.lastPlayCheck) < 10*time.Second {
			return
		}
		keys := m.hardwareKeys.Load()
		m.scheduleHWDetectLocked(false)
		m.hardwareKeys.Store(keys)
	}
	if !w.hurried {
		w.hurried = true
		close(w.playNow)
	}
}

func (m *Manager) runHWDetect(w *hwDetectWorker) {
	defer m.wg.Done()
	defer close(w.done)
	// Nothing waits for a detection that can no longer run.
	defer m.markHardwareReady()
	var quietTick <-chan time.Time
	var retryAt time.Time
	var retryKey string
	retryDelay := time.Second
	if m.opts.hardwareCachePath != "" {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		quietTick = ticker.C
	}
	for {
		select {
		case <-w.ctx.Done():
			m.detecting.Store(false)
			return
		case <-quietTick:
			if !m.detecting.Load() {
				if (w.confirmQuiet || !retryAt.IsZero() && !time.Now().Before(retryAt)) && m.hardwareChecksIdle() {
					retryAt = time.Time{}
					w.confirmQuiet = false
					m.mu.Lock()
					if !m.detecting.Load() && m.scheduleHWDetectLocked(false) {
						w.quietEpoch = w.epoch
					}
					m.mu.Unlock()
					continue
				}
				st := m.currentHardware()
				if hasObservedHardwareFormats(st) && m.hardwareChecksIdle() {
					m.probeObservedFormats(st)
				}
				keys, revision := m.hardwareKeys.Load(), m.hardwareVerdictRevision.Load()
				if keys != nil && keys.full != "" && (keys.full != w.savedKey || revision != w.savedRevision) && hardwareBaselineComplete(st) {
					if m.writeHardwareCache(st, *keys) {
						w.savedKey, w.savedRevision = keys.full, revision
					}
				}
			}
			continue
		case <-w.wake:
		}
		m.mu.Lock()
		if m.closed {
			m.detecting.Store(false)
			m.mu.Unlock()
			return
		}
		if w.doneEpoch == w.epoch {
			m.detecting.Store(false)
			m.mu.Unlock()
			continue
		}
		cfg := m.cfg
		epoch := w.epoch
		forceDecode := w.doneEpoch < w.forceDecodeEpoch
		ctx, cancel := context.WithCancel(context.WithValue(w.ctx, playNowKey{}, w.playNow))
		w.attempt = cancel
		m.mu.Unlock()

		prev := m.currentHardware()
		unconfirmed := prev.pending || prev.unsettled || prev.hw.Name == AccelNone && m.graphicsEnabled(cfg)
		if unconfirmed && epoch != w.quietEpoch {
			// A film never starts this minute over, and neither does the
			// second run after the graphics changed.
			switch epoch {
			case w.repeatEpoch:
			default:
				patience := quietPatience
				if prev.pending {
					patience = firstPatience
				}
				w.quietUntil = time.Now().Add(patience)
			}
			ctx = waitQuietUntil(ctx, w.quietUntil)
		}
		var keys hardwareInputKeys
		if m.opts.hardwareCachePath != "" {
			if epoch == 1 && !forceDecode && !hwConfigChanged(w.startupConfig, cfg) && w.startupConfig.TempDir == cfg.TempDir &&
				w.startupInputs.full != "" {
				keys = w.startupInputs
			} else {
				if forceDecode && w.savedKey != "" {
					m.invalidateHardwareCache(w.savedKey)
				}
				if !m.waitHardwareChecksIdle(ctx) {
					cancel()
					continue
				}
				f := defaultFinder()
				if m.opts.finder != nil {
					f = *m.opts.finder
				}
				if tools, err := m.pendingHardware(f, cfg); err == nil {
					keys, err = m.hardwareInputIdentity(ctx, cfg, tools)
					if err != nil && ctx.Err() == nil {
						m.log.Warn("the graphics card, driver and tools could not be identified, so the graphics are detected at every start and 4K channels stay unchecked", "err", err)
					}
				}
			}
			m.mu.Lock()
			current := !m.closed && epoch == w.epoch && ctx.Err() == nil
			compatible := m.HardwareCompatibilityKey()
			if current && compatible != "" && compatible != keys.compatible {
				// The card that was found last stays in use. The detection below
				// runs beside it and corrects what has changed.
				m.hardwareKeys.Store(nil)
			}
			matched := current && compatible != "" && compatible == keys.compatible && keys.full == w.savedKey && !prev.unsettled && !prev.idleRefresh && !forceDecode
			m.mu.Unlock()
			if !current {
				cancel()
				continue
			}
			if !forceDecode && epoch == 1 && compatible != "" && compatible == keys.compatible {
				for _, device := range prev.devices() {
					if decode, ok := device.feat.decode.(*decodeProbeCache); ok && decode.build != "" {
						m.loadHardwareMeasurements(ctx, device, decode)
					}
				}
			}
			if matched {
				m.mu.Lock()
				accepted := !m.closed && epoch == w.epoch && ctx.Err() == nil
				if accepted {
					w.doneEpoch, w.attempt = epoch, nil
					m.hardwareKeys.Store(&keys)
					if w.savedCompatible == "" {
						m.hardwareVerdictRevision.Add(1)
					}
					m.detecting.Store(false)
				}
				m.mu.Unlock()
				cancel()
				if accepted {
					m.refreshRTXAfterHardware(cfg, false)
					m.markHardwareReady()
					m.syncHardwareHealth()
					m.notifyChange()
				}
				continue
			}
		}
		isCurrent := func() bool {
			m.mu.Lock()
			defer m.mu.Unlock()
			return !m.closed && epoch == w.epoch
		}
		if !forceDecode && keys.full != "" && keys.full == retryKey && prev.encoderAnswers != nil && (playRequested(ctx) || epoch == w.quietEpoch) {
			ctx = context.WithValue(ctx, encoderAnswersKey{}, prev.encoderAnswers)
		} else {
			retryDelay = time.Second
		}
		next, err := m.detectHardwareWhenIdle(ctx, cfg, prev, forceDecode, isCurrent)
		if left, limited := quietOverdue(ctx); limited && left <= 0 && (next == nil || next.unsettled) {
			w.confirmQuiet = true
		}
		if err == nil && keys.full != "" && next != nil && next.detectErr == "" {
			// If a tool or driver was replaced during the probe, the
			// result cannot be saved against the old inputs.
			var confirmed hardwareInputKeys
			if m.waitHardwareChecksIdle(ctx) && isCurrent() {
				confirmed, _ = m.hardwareInputIdentity(ctx, cfg, next)
			}
			if confirmed != keys {
				m.mu.Lock()
				if !m.closed && epoch == w.epoch {
					m.invalidateHardwareFactsLocked()
					// The first use of a card can create its device files or
					// load its driver. What is there now stays, so a second
					// run counts. A third would only chase the changes.
					if epoch != w.repeatEpoch && m.scheduleHWDetectLocked(false) {
						w.repeatEpoch = w.epoch
						m.log.Info("graphics changed while they were detected; detecting once more")
					} else {
						m.log.Warn("graphics detection discarded: the device, driver or tools changed while it ran")
					}
				}
				m.mu.Unlock()
				keys = hardwareInputKeys{}
				next.closeExcept(prev)
				next = nil
			}
		}
		canceled := ctx.Err() != nil
		cancel()
		if err != nil || next == nil || canceled {
			if next != nil && next != prev {
				next.closeExcept(prev)
			}
			notify := false
			m.mu.Lock()
			if m.closed || epoch == w.epoch {
				if !m.closed {
					w.doneEpoch = epoch
					notify = true
				}
				w.attempt = nil
				if w.hurried {
					w.lastPlayCheck = time.Now()
				}
				m.detecting.Store(false)
			}
			m.mu.Unlock()
			if notify {
				// The latest request failed: work stops waiting and runs
				// with the state as it stands.
				m.markHardwareReady()
				m.notifyChange()
			}
			continue
		}

		var toClose []*hardwareState
		published := false
		m.mu.Lock()
		if !m.closed && epoch == w.epoch {
			w.doneEpoch = epoch
			w.attempt = nil
			old := prev
			if next != prev {
				old = m.state.Swap(next)
			}
			if w.hurried {
				w.lastPlayCheck = time.Now()
			}
			m.detecting.Store(false)
			if next.detectErr == "" {
				if keys.full != "" {
					m.hardwareKeys.Store(&keys)
				}
				m.graphErr = ""
			}
			if old != nil && old != emptyHardwareState && old != next {
				if m.sessionsIdleLocked() {
					toClose = append(append(toClose, m.retired...), old)
					m.retired = nil
				} else {
					m.retired = append(m.retired, old)
				}
			}
			published = true
		}
		m.mu.Unlock()

		if !published {
			if next != prev {
				next.closeExcept(prev)
			}
			continue
		}

		retryAt = time.Time{}
		retryKey = keys.full
		if retryKey != "" && next.encoderAnswers != nil {
			// A temporary refusal can outlast the first few seconds.
			// Keep asking only while idle and reuse every settled answer.
			retryAt = time.Now().Add(retryDelay)
			retryDelay = min(2*retryDelay, 5*time.Minute)
		}
		if next == prev {
			continue
		} // unchanged retry, still completed and backed off
		if previews := m.seekPreviews.Load(); previews != nil && next.ffmpeg != "" {
			previews.SetFFmpeg(next.ffmpeg)
		}
		for _, old := range toClose {
			old.closeExcept(next)
		}
		if prev.pending {
			prev = nil
		}
		m.primeHardwareDecode(next, prev, cfg, forceDecode)
		if next.detectErr == "" && keys.full != "" {
			revision := m.hardwareVerdictRevision.Add(1)
			if hardwareBaselineComplete(next) && m.writeHardwareCache(next, keys) {
				w.savedKey, w.savedRevision = keys.full, revision
			}
		}
		m.refreshRTXAfterHardware(cfg, true)
		m.markHardwareReady()
		m.syncHardwareHealth()
		m.notifyChange()
	}
}

func (m *Manager) sessionsIdleLocked() bool {
	return len(m.sessions) == 0 && len(m.httpSessions) == 0 && len(m.encoders) == 0 && len(m.slotHolders) == 0 && m.encodingLocked("") == 0
}

func (m *Manager) hardwareChecksIdle() bool {
	m.mu.Lock()
	idle := !m.closed && m.encodingLocked("") == 0
	m.mu.Unlock()
	return idle && (m.opts.hardwareProbeIdle == nil || m.opts.hardwareProbeIdle())
}

func (m *Manager) currentHardwareContains(st *hardwareState) bool {
	return slices.ContainsFunc(m.currentHardware().devices(), func(device *hardwareState) bool {
		return device == st || st.original != nil && device.original == st.original
	})
}

func (m *Manager) waitHardwareChecksIdle(ctx context.Context) bool {
	for ctx.Err() == nil {
		if left, limited := quietOverdue(ctx); limited && left <= 0 || m.hardwareChecksIdle() {
			return true
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-playNow(ctx):
			timer.Stop()
		case <-timer.C:
		}
	}
	return false
}

// Recheck direct playback after reserving the analysis slot. Encoder
// admission can preempt managed measurements without waiting for them.
func (m *Manager) waitForHardwareAnalysis(ctx context.Context) (context.Context, func() bool) {
	if m.opts.hardwareCachePath == "" {
		return vaapiCalibration.waitIdle(ctx)
	}
	for m.waitHardwareChecksIdle(ctx) {
		quiet, finish := vaapiCalibration.waitIdleFor(ctx, false)
		if finish == nil || besideViewers(quiet) || m.hardwareChecksIdle() {
			return quiet, finish
		}
		finish()
	}
	return nil, nil
}

func (m *Manager) detectHardwareWhenIdle(ctx context.Context, cfg config.Transcode, prev *hardwareState, force bool, current func() bool) (*hardwareState, error) {
	probe := func(run context.Context) (*hardwareState, error) {
		run, cancel := context.WithTimeout(run, hardwareTestLimit(run, 2*time.Minute))
		defer cancel()
		return m.detectHardware(run, cfg, prev, false, force)
	}
	if m.opts.hardwareCachePath == "" {
		return probe(ctx)
	}
	for m.waitHardwareChecksIdle(ctx) {
		if !current() {
			return nil, context.Canceled
		}
		quiet, finish := vaapiCalibration.waitIdleFor(ctx, false)
		if finish == nil {
			break
		}
		if besideViewers(quiet) {
			m.log.Info("detecting the graphics beside viewers; the server did not become quiet")
		} else if !m.hardwareChecksIdle() {
			finish()
			continue
		}
		next, err := probe(quiet)
		if finish() {
			return next, err
		}
		if next != nil && next != prev {
			next.closeExcept(prev)
		}
	}
	return nil, ctx.Err()
}

func (m *Manager) probeObservedFormats(st *hardwareState) {
	for _, device := range st.devices() {
		if c, ok := device.feat.decode.(*decodeProbeCache); ok {
			c.checkObserved()
		}
	}
}

func hasObservedHardwareFormats(st *hardwareState) bool {
	for _, device := range st.devices() {
		if c, ok := device.feat.decode.(*decodeProbeCache); ok {
			c.mu.Lock()
			c.observeUnfinishedLocked()
			pending := len(c.observed) != 0
			c.mu.Unlock()
			if pending {
				return true
			}
		}
	}
	return false
}

func (m *Manager) closeRetiredHardwareIfIdle() {
	m.mu.Lock()
	if len(m.retired) == 0 || !m.sessionsIdleLocked() {
		m.mu.Unlock()
		return
	}
	cur := m.currentHardware()
	toClose := m.retired
	m.retired = nil
	m.mu.Unlock()
	for _, st := range toClose {
		st.closeExcept(cur)
	}
}

func (m *Manager) primeHardwareDecode(st, prev *hardwareState, cfg config.Transcode, forceDecode bool) {
	if st == nil || cfg.VideoEncodeBlocked() {
		return
	}
	for _, device := range st.devices() {
		var previous *hardwareState
		if prev != nil {
			for _, candidate := range prev.devices() {
				if candidate.hw.Name == device.hw.Name && candidate.hw.Device == device.hw.Device {
					previous = candidate
					break
				}
			}
		}
		m.primeDeviceDecode(device, previous, forceDecode)
	}
}

func (m *Manager) primeDeviceDecode(st, prev *hardwareState, forceDecode bool) {
	decode, ok := st.feat.decode.(*decodeProbeCache)
	if !ok {
		return
	}
	if decode.nonblocking {
		m.prepareCommonHardwareFormats(st, prev, decode, forceDecode)
		return
	}
	if forceDecode {
		switch st.hw.Name {
		case AccelVAAPI, AccelQSV, AccelNVENC, AccelVideoToolbox, AccelAMF:
			keys := []decodeKey{sourceDecodeKey(st.hw, &main10DecodeSample)}
			if prev != nil {
				if prevCache, ok := prev.feat.decode.(*decodeProbeCache); ok {
					keys = append(keys, prevCache.knownDecodeKeys(st.hw)...)
				}
			}
			decode.enqueueForce(keys...)
		}
		return
	}
	if m.opts.capabilityVersion != "" && (st.hw.Name == AccelQSV || st.hw.Name == AccelVAAPI) {
		decode.supports(st.hw, &main10DecodeSample)
	}
}

func (m *Manager) failedLiveDetectionState(prev *hardwareState, err error) *hardwareState {
	msg := fmt.Sprintf("Configured FFmpeg path could not be used: %v", err)
	m.log.Warn("hardware re-detection failed; keeping previous FFmpeg state", "err", err)
	if prev == nil {
		return &hardwareState{
			hw:        core.HWAccel{Name: AccelNone},
			reason:    msg,
			detectErr: msg,
		}
	}
	cp := *prev
	cp.pending = false
	cp.detectErr = msg
	if cp.hw.Name == "" || cp.hw.Name == AccelNone {
		cp.reason = msg
	}
	return &cp
}

// losesEncoders reports that a card in use now has fewer encoders in next.
func losesEncoders(now *hardwareState, next []*hardwareState) bool {
	return slices.ContainsFunc(now.devices(), func(card *hardwareState) bool {
		return card.hw.Name != AccelNone && !slices.ContainsFunc(next, func(st *hardwareState) bool {
			return st.hw.Name == card.hw.Name && st.hw.Device == card.hw.Device &&
				!slices.ContainsFunc(card.hw.Encoders, func(encoder string) bool { return !slices.Contains(st.hw.Encoders, encoder) })
		})
	})
}

var errGraphicsBusy = errors.New("transcode: viewers kept the graphics card busy")

type encoderAnswersKey struct{}

func (m *Manager) detectHardware(ctx context.Context, cfg config.Transcode, prev *hardwareState, initial, forceDecode bool) (*hardwareState, error) {
	// The first detection of a deferred manager: nothing probed to carry
	// over, and a failure keeps the executables it found.
	first := initial
	failed := prev
	if prev != nil && prev.pending {
		first, prev = true, nil
	}
	f := defaultFinder()
	if m.opts.finder != nil {
		f = *m.opts.finder
	}
	ffmpeg, ffprobe, err := f.discover(cfg.FFmpegPath, cfg.FFprobePath)
	if err != nil {
		if initial {
			return nil, err
		}
		return m.failedLiveDetectionState(failed, err), nil
	}
	var cutShort atomic.Bool
	runner := m.runner
	if guarded, ok := runner.(hardwareRunner); ok {
		guarded.cutShort = &cutShort
		runner = guarded
	}
	version, err := toolVersion(ctx, runner, ffmpeg)
	if err != nil {
		if initial || ctx.Err() != nil {
			return nil, err
		}
		return m.failedLiveDetectionState(failed, err), nil
	}
	graphics := m.graphicsEnabled(cfg)
	feat, err := probeFeatures(ctx, runner, ffmpeg, !cfg.VideoEncodeBlocked(), graphics)
	if err != nil {
		if initial || ctx.Err() != nil {
			return nil, err
		}
		return m.failedLiveDetectionState(failed, err), nil
	}
	feat.goos = f.goos
	// FFmpeg build identity: detects the patched segment-clock encoder, independent of client frontend.
	feat.jellyfinSegmentClock = strings.Contains(strings.ToLower(version), "jellyfin")
	// Only a worker retry with a known matching hardware and tools key
	// carries answers. Keep routine probe chatter out of the normal log.
	log := m.log
	retry := ctx.Value(encoderAnswersKey{}) != nil && prev != nil && prev.ffmpeg == ffmpeg && prev.version == version
	if retry {
		log = slog.New(slog.DiscardHandler)
	}
	if !feat.hasEncoder("libx264") {
		log.Warn("ffmpeg has no libx264; CPU transcoding unavailable", "ffmpeg", ffmpeg)
	}
	mode := cfg.HWAccel
	if !m.opts.detectHW {
		mode = AccelNone
	}
	statDev := m.opts.statDevice
	if statDev == nil {
		statDev = deviceExists
	}
	detector := hwDetector{
		runner:        runner,
		ffmpeg:        ffmpeg,
		goos:          f.goos,
		log:           log,
		statDevice:    statDev,
		renderDevices: m.opts.renderDevices,
		vendor:        m.opts.gpuVendor,
	}
	if graphics && m.opts.hardwareCachePath != "" {
		previous, _ := ctx.Value(encoderAnswersKey{}).(map[string]string)
		if prev == nil || prev.ffmpeg != ffmpeg || prev.version != version {
			previous = nil
		}
		detector.checks = &encoderChecks{answers: map[string]string{}}
		maps.Copy(detector.checks.answers, previous)
	}
	if !graphics {
		feat = feat.withoutHardwareFilters()
	} else if feat.hwaccels["opencl"] && feat.hasFilter("tonemap_opencl") {
		if m.opts.hardwareCachePath != "" {
			// A full background refresh also validates the OpenCL path before
			// exposing it, so the first playback never runs that check.
			feat.openCL = newOpenCLProbeFor(ctx, detector)
			feat.canOpenCLToneMap()
		} else {
			key := [2]string{ffmpeg, version}
			probe, _ := openCLProbes.LoadOrStore(key, newOpenCLProbe(detector))
			feat.openCL = probe.(*openCLProbe)
		}
	}
	hw := core.HWAccel{Name: AccelNone}
	var inventory []core.HWAccel
	reason := ""
	if !cfg.VideoEncodeBlocked() {
		hw, reason = detector.detectDevices(ctx, mode, cfg.VAAPIDevice, feat, &inventory)
	} else {
		reason = hardwareProbingSkipped
		if first {
			m.rtx.mu.Lock()
			m.rtx.support = core.VideoEnhancementSupport{SetupState: "off", Backend: rtxBackend, Reason: hardwareProbingSkipped}
			m.rtx.mu.Unlock()
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	videoEncoderUnavailable := false
	if !cfg.VideoEncodeBlocked() && len(hw.Encoders) == 0 {
		videoEncoderUnavailable = !feat.hasEncoder("libx264")
		if !videoEncoderUnavailable {
			args := []string{"-hide_banner", "-nostdin", "-loglevel", "error",
				"-f", "lavfi", "-i", "color=size=64x64:rate=1", "-frames:v", "1",
				"-c:v", "libx264", "-threads", "1", "-f", "null", "-"}
			if err := detector.testRun(ctx, args); err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				videoEncoderUnavailable = true
				log.Warn("CPU video encoder failed its startup check", "err", err)
			}
		}
	}

	if m.opts.runtimeDir == "" && m.opts.hardwareCachePath == "" && !cfg.VideoEncodeBlocked() {
		m.detectRTX(ctx, f.goos, cfg.RTXVideo.ExecutablePath)
	}
	if err := os.MkdirAll(m.tempDir, 0o755); err != nil {
		if initial {
			return nil, fmt.Errorf("transcode: temp dir: %w", err)
		}
		return m.failedLiveDetectionState(failed, err), nil
	}

	if len(inventory) == 0 {
		inventory = []core.HWAccel{hw}
	}
	doviTool, _ := f.find("dovi_tool", "", filepath.Dir(ffmpeg))
	checks := detector.checks
	detector.checks = nil // never memoize later format checks
	detector.log = m.log
	var states []*hardwareState
	for _, device := range inventory {
		var previous *hardwareState
		if prev != nil {
			for _, candidate := range prev.devices() {
				if candidate.hw.Name == device.Name && candidate.hw.Device == device.Device {
					previous = candidate
					break
				}
			}
		}
		state := m.makeHardwareState(ctx, detector, ffprobe, version, feat, device, previous, initial, forceDecode, nil)
		state.doviTool = doviTool
		if decode, ok := state.feat.decode.(*decodeProbeCache); ok && decode.nonblocking {
			decode.doviTool = doviTool
		}
		states = append(states, state)
		if ctx.Err() != nil {
			for _, state := range states {
				state.close()
			}
			return nil, ctx.Err()
		}
	}
	if cutShort.Load() && besideViewers(ctx) && prev != nil && losesEncoders(prev, states) {
		// The viewers use the card, so a refusal says nothing against it.
		for _, state := range states {
			state.closeExcept(prev)
		}
		return nil, errGraphicsBusy
	}
	st := states[0]
	configured := normalizeHWAccelMode(mode)
	for _, candidate := range accelCandidates {
		if configured == candidate.name {
			st.configuredEncoderFamily = configured
			break
		}
	}
	st.reason = reason
	st.videoEncoderUnavailable = videoEncoderUnavailable
	st.alternatives = states[1:]
	found := func(name string) bool {
		return slices.ContainsFunc(states, func(device *hardwareState) bool { return device.hw.Name == name })
	}
	if checks != nil && checks.open {
		st.encoderAnswers = checks.answers
		st.retryEncoder = checks.encoderOpen && hw.Name == AccelNone
	}
	st.unsettled = st.encoderAnswers != nil || cutShort.Load() || feat.probeDetail != "" || videoEncoderUnavailable ||
		graphics && (found(AccelNone) || st.configuredEncoderFamily != "" && !found(st.configuredEncoderFamily))
	if retry && sameOpenCheck(prev, st) {
		st.closeExcept(prev)
		return prev, nil
	}
	m.log.Info("transcoder ready", "ffmpeg", ffmpeg, "ffprobe", ffprobe, "version", version,
		"hwaccel", hw.Name, "encoders", hw.Encoders, "devices", len(states), "tempDir", m.tempDir)
	return st, nil
}

func sameOpenCheck(old, next *hardwareState) bool {
	if next.encoderAnswers == nil || !maps.Equal(old.encoderAnswers, next.encoderAnswers) ||
		old.retryEncoder != next.retryEncoder || old.reason != next.reason || old.videoEncoderUnavailable != next.videoEncoderUnavailable ||
		old.ffprobe != next.ffprobe || old.doviTool != next.doviTool || old.detectErr != "" {
		return false
	}
	return slices.EqualFunc(old.devices(), next.devices(), func(a, b *hardwareState) bool {
		return reflect.DeepEqual(a.hw, b.hw) && reflect.DeepEqual(saveHardwareFeatures(a.feat), saveHardwareFeatures(b.feat))
	})
}

func (m *Manager) makeHardwareState(ctx context.Context, detector hwDetector, ffprobe, version string, feat features, hw core.HWAccel, prev *hardwareState, initial, forceDecode bool, restored *cachedHardwareDevice) *hardwareState {
	ffmpeg := detector.ffmpeg
	if restored == nil && m.opts.hardwareCachePath != "" && hw.Name == AccelVAAPI {
		facts := loadDRMGraphicsFacts(vaapiDevice(hw))
		feat.drm = &facts
	}
	if hw.Name == AccelNVENC && restored == nil {
		feat.cudaP010ToneMap = probeCUDAP010(ctx, detector, hw, feat)
		if ctx.Value(encoderAnswersKey{}) == nil {
			m.log.Info("CUDA P010 tone-map probe", "available", feat.cudaP010ToneMap)
		}
	}
	useDecodeCache := initial || prev == nil
	if !initial && prev != nil {
		_, useDecodeCache = prev.feat.decode.(*decodeProbeCache)
	}
	var decode *decodeProbeCache
	if useDecodeCache {
		decode = newDecodeProbeCache(m.runner, ffmpeg, ffprobe, m.tempDir, feat.encoders)
		decode.db, decode.log = m.opts.decodeDB, m.log
		decode.now, decode.goos = m.opts.now, detector.goos
		decode.onChange = m.notifyChange
		decode.node = m.opts.capabilityNode
		decode.nonblocking = m.opts.hardwareCachePath != "" || m.opts.hardwareSource != nil
		if decode.nonblocking {
			if m.opts.hardwareCachePath != "" {
				decode.onChange = func() {
					m.hardwareVerdictRevision.Add(1)
					m.notifyChange()
				}
			}
		}
		hwSnap := hw
		if m.opts.capabilityVersion != "" && hw.Name != AccelNone && hw.Name != "" {
			decode.identity = func(ctx context.Context) string { return capabilityDeviceIdentity(ctx, m.runner, ffmpeg, hwSnap) }
		}
		if forceDecode {
			decode.retestAll = true
		}
		if restored != nil {
			decode.restoreHardwareCache(*restored)
		}
		feat.decode = decode
		feat.qsvToneMap = &qsvToneMapCache{decode}
	} else if prev != nil {
		feat.decode = prev.feat.decode
	}

	if hw.Name == AccelVAAPI && !hw.NoGPUTonemap && feat.hwaccels["vulkan"] && feat.hasFilter("libplacebo") {
		if m.opts.hardwareSource != nil {
			feat.vaapiVulkan = &vaapiVulkanState{device: vaapiDevice(hw), log: m.log}
		} else {
			feat.vaapiVulkan = vaapiVulkanStateFor(hw, m.log)
		}
		detector.vaapiVulkan = feat.vaapiVulkan
	}
	if decode != nil {
		probeDetector := detector
		probeDetector.background = true
		feat.vaapiToneMap = newVAAPIToneMapper(decode, probeDetector, feat, hw, ffprobe, m.tempDir)
	}

	st := &hardwareState{
		ffmpeg:  ffmpeg,
		ffprobe: ffprobe,
		version: version,
		hw:      hw,
		feat:    feat,
	}
	st.original = st
	if decode != nil && decode.nonblocking {
		until, limited := ctx.Value(quietUntilKey{}).(time.Time)
		decode.analysis = func(ctx context.Context) (context.Context, func() bool) {
			if limited {
				ctx = waitQuietUntil(ctx, until)
			}
			quiet, finish := m.waitForHardwareAnalysis(ctx)
			if finish != nil && !m.currentHardwareContains(st) {
				finish()
				return nil, nil
			}
			return quiet, finish
		}
	}
	if restored == nil {
		m.loadHardwareMeasurements(ctx, st, decode)
	}

	if ctx.Value(encoderAnswersKey{}) != nil {
		return st
	}
	m.log.Info("ffmpeg features", "ffmpeg", ffmpeg, "version", version,
		"filters", featureLine(st.feat), "encoders", encoderLine(st.feat),
		"filtersProbed", st.feat.filtersProbed, "probe", probeState(st.feat))
	// Treat listed device paths as pending in the startup log. Capability
	// reporting and graph planning resolve them on demand.
	if notice := m.limitationFor(st, st.feat.vaapiToneMap != nil || st.feat.listsOpenCLToneMap()); notice != "" {
		m.log.Warn("transcoder limitation", "notice", notice)
	}
	return st
}

func (m *Manager) loadHardwareMeasurements(ctx context.Context, st *hardwareState, decode *decodeProbeCache) {
	if decode != nil && decode.nonblocking && decode.db != nil {
		if decode.retestAll {
			decode.buildOnce.Do(func() { decode.identifyBuildFor(ctx) })
		} else {
			decode.loadStoredHardwareVerdicts(ctx, st.hw)
		}
	}
}
