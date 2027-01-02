package transcode

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	hardwareQueueWait = 2 * time.Second
	// Units are half a 1080p 8-bit encode. A UHD 8-bit encode occupies
	// the integrated budget and Main10 uses twice the units per pixel.
	integratedEncodeBudget = 8
	discreteEncodeBudget   = 16
)

// Keep the existing playback capacity classification across protocol adapters.
var errHardwareCapacity = fmt.Errorf("graphics processor busy: %w", ErrTooManyTranscodes)
var errVAAPIUHDDecodeBusy = fmt.Errorf("UHD VA-API decoder busy: %w", errHardwareCapacity)
var errHardwareHangs = fmt.Errorf("an earlier check of the graphics processor has not ended: %w", errHardwareCapacity)

type hardwareLoad struct {
	width, height int
	tenBit        bool
	amdUHDDecode  bool
}

func (s runSpec) hardwareLoad() hardwareLoad {
	v := s.Info.Video()
	if v == nil {
		return hardwareLoad{}
	}
	pic := planPicture(s, v, s.Decision.VideoCodec)
	w, h := pic.w, pic.h
	if s.Target != nil {
		w, h = s.Target.width, s.Target.height
	}
	load := hardwareLoad{width: w, height: h, tenBit: pic.tenBit}
	load.amdUHDDecode = !s.SoftwareDecode && s.Decision.EncodesVideo(s.Info) && s.Features.amdVAAPIUHDHEVC(s.Accel, v)
	return load
}

func (l hardwareLoad) weight(budget int) int {
	if l.width <= 0 || l.height <= 0 {
		return budget
	}
	pixels := float64(l.width) * float64(l.height)
	units := 2 * pixels / (1920 * 1080)
	if l.tenBit {
		units *= 2
	}
	return int(min(float64(budget), max(1, math.Ceil(units))))
}

// hardwareCommand recognizes the final encoder arguments, including probes.
// Pure copies and decode-only workers have no video encoder to charge.
// A managed UHD VA-API decoder can still reserve the device decode slot.
func hardwareCommand(c Command) (device string, budget, weight int) {
	var backend, renderNode, adapter string
	streams := 0
	if c.hardwareBackend != "" {
		backend, streams = c.hardwareBackend, 1
	}
	for i := 0; i+1 < len(c.Args); i++ {
		value := c.Args[i+1]
		switch arg := c.Args[i]; {
		case arg == "-c:v" || strings.HasPrefix(arg, "-c:v:"):
			if name := hardwareVideoBackend(value); name != "" {
				backend = name
				streams++
			}
		case arg == "-vaapi_device" || arg == "-qsv_device":
			if absDevicePath(value) {
				renderNode = value
			}
		case arg == "-init_hw_device":
			if _, path, ok := strings.Cut(value, ":"); ok && absDevicePath(path) {
				renderNode, _, _ = strings.Cut(path, ",")
			}
		case arg == "-gpu":
			adapter = value
		}
	}
	if streams == 0 && c.hardwareLoad.amdUHDDecode && hasHardwareDecode(c.Args) {
		backend = AccelVAAPI
	}

	switch backend {
	case AccelVAAPI, AccelQSV, AccelAMF:
		budget = integratedEncodeBudget
		if renderNode == "" && (backend == AccelVAAPI || backend == AccelQSV && c.hardwareDevice != "") {
			renderNode = c.hardwareDevice
			if renderNode == "" {
				renderNode = DefaultVAAPIDevice
			}
		}
		device = backend + ":default"
	case AccelNVENC:
		budget = discreteEncodeBudget
		if adapter == "" {
			adapter = nvencDevice(core.HWAccel{Name: backend, Device: c.hardwareDevice})
		}
		if adapter == "" || adapter == "any" || adapter == "-1" {
			adapter = "0"
		}
		device = backend + ":" + adapter
	case AccelVideoToolbox:
		budget, device = discreteEncodeBudget, backend+":default"
	default:
		return "", 0, 0
	}
	if renderNode != "" {
		device = filepath.Clean(renderNode)
		if path, err := filepath.EvalSymlinks(device); err == nil {
			device = path
		}
		// cardN and renderDN aliases can name the same physical device.
		if path, err := filepath.EvalSymlinks(filepath.Join("/sys/class/drm", filepath.Base(device), "device")); err == nil {
			device = path
		}
	}
	if c.hardwareDecodeOnly {
		return device, budget, 0
	}
	return device, budget, streams * c.hardwareLoad.weight(budget)
}

// Scope playback IDs to the Manager. Probes and other standalone commands
// have independent reservations even when they use the same device.
type hardwareOwner struct {
	manager *Manager
	session string
}

type hardwareSlotKey struct {
	owner      hardwareOwner
	standalone *hardwareReservation
}

type hardwareDeviceState struct {
	used  int
	slots map[hardwareSlotKey]map[*hardwareReservation]struct{}
	// left is a check that the driver doesn't let go of. While it lives no other check of
	// the device begins, or they would pile up. Films may still use it.
	left <-chan struct{}
}

func (s *hardwareDeviceState) hangs() bool {
	if s == nil || s.left == nil {
		return false
	}
	select {
	case <-s.left:
		s.left = nil
		return false
	default:
		return true
	}
}

type hardwareUsage struct {
	ownSlots, otherSlots   int
	ownWeight, otherWeight int
	briefWeight            int // the part of otherWeight that is free in a moment
	otherUHDDecode         bool
}

func (s *hardwareDeviceState) usage(key hardwareSlotKey) hardwareUsage {
	var usage hardwareUsage
	if s == nil {
		return usage
	}
	for slot, claims := range s.slots {
		var weight int
		var decode bool
		brief := true
		for claim := range claims {
			brief = brief && claim.brief
			weight = max(weight, claim.weight)
			decode = decode || claim.uhdDecode
		}
		if slot == key {
			usage.ownSlots++
			usage.ownWeight = weight
		} else {
			usage.otherSlots++
			usage.otherWeight += weight
			if brief {
				usage.briefWeight += weight
			}
			usage.otherUHDDecode = usage.otherUHDDecode || decode
		}
	}
	return usage
}

// refusal knows one reason for a stream: the chip that hangs on a second UHD input.
// How much a card can do at once is for its driver to say, and for the owner's number
// of streams. A stream that the driver refuses goes to the processor by itself. Ether's
// own checks are no stream: they keep to our count and wait while the card is in use.
func (u hardwareUsage) refusal(budget, weight int, uhdDecode, check bool) error {
	if uhdDecode && u.otherUHDDecode {
		return errVAAPIUHDDecodeBusy
	}
	if check && u.otherWeight+max(u.ownWeight, weight) > budget {
		return errHardwareCapacity
	}
	return nil
}

// checksCard reports one of Ether's own checks and measurements, which no viewer
// waits for.
func (c Command) checksCard() bool { return c.hardwareProbe || c.measuring }

// onlyBrief reports that nothing but short jobs stands in the way of weight.
func (u hardwareUsage) onlyBrief(budget, weight int, uhdDecode, check bool) bool {
	u.otherWeight -= u.briefWeight
	return u.refusal(budget, weight, uhdDecode, check) == nil
}

func (u hardwareUsage) logDecision(log *slog.Logger, owner hardwareOwner, device string, budget, weight int, err error) {
	if log != nil && owner.session != "" {
		log.Info("GPU capacity decision", "session", owner.session, "device", device,
			"sessionSlots", u.ownSlots, "otherSlots", u.otherSlots,
			"sessionUnits", u.ownWeight, "otherUnits", u.otherWeight, "requestedUnits", weight,
			"limitUnits", budget, "admitted", err == nil, "reason", err)
	}
}

type hardwareCapacity struct {
	mu      sync.Mutex
	devices map[string]*hardwareDeviceState
	changed chan struct{}
}

var hostHardwareCapacity hardwareCapacity

type hardwareReservation struct {
	gate      *hardwareCapacity
	state     *hardwareDeviceState
	device    string
	key       hardwareSlotKey
	weight    int
	uhdDecode bool
	brief     bool // a check or a title card, over in a moment
	log       *slog.Logger
	borrowed  int  // processes using this claim
	released  bool // the session gave up its claim
	route     hardwareRoute
}

func (c Command) hardwareSlot(device string) hardwareSlotKey {
	if held := c.hardwareReservation; held != nil && held.device == device {
		return held.key
	}
	return hardwareSlotKey{owner: c.hardwareOwner}
}

func (g *hardwareCapacity) otherLoad(device string, c Command) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.devices[device].usage(c.hardwareSlot(device)).otherWeight
}

// hardwareDenial says why a device has no room for a command.
type hardwareDenial struct {
	device         string
	budget, weight int
	usage          hardwareUsage
	cause          error
}

func (d hardwareDenial) String() string {
	return fmt.Sprintf("%s (%s), %d of %d in use, %d needed", d.device, d.cause,
		d.usage.otherWeight+d.usage.ownWeight, d.budget, d.weight)
}

func (g *hardwareCapacity) denial(c Command, log *slog.Logger) *hardwareDenial {
	device, budget, weight := hardwareCommand(c)
	if budget == 0 {
		return nil
	}
	g.mu.Lock()
	st := g.devices[device]
	key := c.hardwareSlot(device)
	usage := st.usage(key)
	err := usage.refusal(budget, weight, c.hardwareLoad.amdUHDDecode && hasHardwareDecode(c.Args), c.checksCard())
	g.mu.Unlock()
	if err != nil {
		usage.logDecision(log, key.owner, device, budget, weight, err)
		return &hardwareDenial{device: device, budget: budget, weight: weight, usage: usage, cause: err}
	}
	return nil
}

func (g *hardwareCapacity) acquire(ctx context.Context, c Command, log *slog.Logger) (*hardwareReservation, error) {
	device, budget, weight := hardwareCommand(c)
	if budget == 0 {
		return nil, nil
	}
	uhdDecode := c.hardwareLoad.amdUHDDecode && hasHardwareDecode(c.Args)
	queueLimit := hardwareQueueWait
	if c.hardwareProbe {
		// A busy device must not be mistaken for a missing encoder when
		// another Manager initializes or checks a supported profile.
		queueLimit = hardwareTestLimit(ctx, 20*time.Second)
	}
	afterBrief := time.Until(c.hardwareAfterBrief)
	if afterBrief > 0 {
		queueLimit = min(queueLimit, afterBrief)
	}
	wait, cancel := context.WithTimeout(ctx, queueLimit)
	defer cancel()
	queued := false
	for {
		g.mu.Lock()
		if err := wait.Err(); err != nil {
			g.mu.Unlock()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			log.Info("Graphics processor stayed busy", "device", device, "requested", weight, "limit", budget)
			return nil, errHardwareCapacity
		}
		if g.devices == nil {
			g.devices = make(map[string]*hardwareDeviceState)
		}
		state := g.devices[device]
		if state == nil {
			state = &hardwareDeviceState{}
			g.devices[device] = state
		}
		if c.hardwareProbe && state.hangs() {
			g.mu.Unlock()
			return nil, errHardwareHangs
		}
		used := state.used
		key := hardwareSlotKey{owner: c.hardwareOwner}
		usage := state.usage(key)
		// Concurrent UHD VA-API inputs from different viewers can hang VCN
		// even when their downscaled outputs fit the encode budget.
		refusal := usage.refusal(budget, weight, uhdDecode, c.checksCard())
		if refusal == nil {
			res := &hardwareReservation{gate: g, state: state, device: device, key: key, weight: weight, uhdDecode: uhdDecode, brief: c.hardwareBrief || c.hardwareProbe, log: log}
			if key.owner.session == "" {
				res.key = hardwareSlotKey{standalone: res}
			}
			if state.slots == nil {
				state.slots = make(map[hardwareSlotKey]map[*hardwareReservation]struct{})
			}
			if state.slots[res.key] == nil {
				state.slots[res.key] = make(map[*hardwareReservation]struct{})
			}
			state.slots[res.key][res] = struct{}{}
			state.used = usage.otherWeight + max(usage.ownWeight, weight)
			g.mu.Unlock()
			usage.logDecision(log, key.owner, device, budget, weight, nil)
			return res, nil
		}
		waits := !c.hardwareTry || afterBrief > 0 && refusal == errHardwareCapacity && usage.onlyBrief(budget, weight, uhdDecode, c.checksCard())
		if !waits || refusal == errVAAPIUHDDecodeBusy {
			g.mu.Unlock()
			usage.logDecision(log, key.owner, device, budget, weight, refusal)
			return nil, refusal
		}
		if g.changed == nil {
			g.changed = make(chan struct{})
		}
		changed := g.changed
		g.mu.Unlock()
		if !queued {
			log.Info("Waiting for the graphics processor", "device", device, "requested", weight, "running", used, "limit", budget)
			queued = true
		}
		select {
		case <-wait.Done():
		case <-changed:
		}
	}
}

func (r *hardwareReservation) leaveBehind(gone <-chan struct{}) {
	r.gate.mu.Lock()
	r.state.left = gone
	r.gate.mu.Unlock()
	r.log.Warn("Graphics processor is not checked again until its driver has ended the last check", "device", r.device)
}

func (r *hardwareReservation) release() {
	if r == nil {
		return
	}
	g := r.gate
	g.mu.Lock()
	defer g.mu.Unlock()
	if r.released {
		return
	}
	r.released = true
	if r.borrowed == 0 {
		r.unchargeLocked()
	}
}

func (r *hardwareReservation) refusalLocked(c Command, device string, budget, weight int, usage hardwareUsage) error {
	if r.device != device || r.released || (r.borrowed != 0 && r.key.owner.session == "") {
		return errHardwareCapacity
	}
	return usage.refusal(budget, weight, c.hardwareLoad.amdUHDDecode && hasHardwareDecode(c.Args), c.checksCard())
}

func (r *hardwareReservation) borrow(c Command) error {
	device, budget, weight := hardwareCommand(c)
	r.gate.mu.Lock()
	usage := r.state.usage(r.key)
	err := r.refusalLocked(c, device, budget, weight, usage)
	if err == nil {
		r.extendLocked(c, weight, usage)
		r.borrowed++
	}
	r.gate.mu.Unlock()
	usage.logDecision(r.log, r.key.owner, device, budget, weight, err)
	return err
}

// Keep the stronger claim when a shorter opening or a smaller rung borrows it.
func (r *hardwareReservation) extendLocked(c Command, weight int, usage hardwareUsage) {
	r.weight = max(r.weight, weight)
	r.uhdDecode = r.uhdDecode || (c.hardwareLoad.amdUHDDecode && hasHardwareDecode(c.Args))
	r.state.used = usage.otherWeight + max(usage.ownWeight, weight)
}

func (r *hardwareReservation) returnBorrowed() {
	r.gate.mu.Lock()
	defer r.gate.mu.Unlock()
	r.borrowed--
	if r.released && r.borrowed == 0 {
		r.unchargeLocked()
	}
}

func (r *hardwareReservation) unchargeLocked() {
	g := r.gate
	claims := r.state.slots[r.key]
	delete(claims, r)
	if len(claims) == 0 {
		delete(r.state.slots, r.key)
	}
	r.state.used = r.state.usage(hardwareSlotKey{}).otherWeight
	if g.changed != nil {
		close(g.changed)
		g.changed = nil
	}
}

type hardwareRunner struct {
	Runner
	gate *hardwareCapacity
	log  *slog.Logger
	// channels is charged for software encodes that Live TV must leave room for.
	channels *channelLedger
	// cutShort, when set, notes a command that ended without an answer.
	cutShort *atomic.Bool
	// processor counts the running commands that convert video on the processor.
	processor *atomic.Int32
}

// processorCount is one conversion's part in hardwareRunner.processor.
type processorCount struct {
	total     *atomic.Int32
	mu        sync.Mutex
	in, ended bool
}

func (r hardwareRunner) countProcessor(c Command) *processorCount {
	if r.processor == nil || !c.convertsOnProcessor() {
		return nil
	}
	n := &processorCount{total: r.processor}
	n.set(true)
	return n
}

func (n *processorCount) set(in bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.setLocked(in)
}

func (n *processorCount) setLocked(in bool) {
	if in == n.in || n.ended {
		return
	}
	n.in = in
	if in {
		n.total.Add(1)
	} else {
		n.total.Add(-1)
	}
}

func (n *processorCount) end() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.setLocked(false)
	n.ended = true
}

// processorProcess leaves the count while it is held: a film that is far enough
// ahead, or whose viewer paused, needs no processor.
type processorProcess struct {
	Process
	count *processorCount
}

func (p *processorProcess) Pause() error {
	err := p.Process.Pause()
	if err == nil {
		p.count.set(false)
	}
	return err
}

func (p *processorProcess) Resume() error {
	err := p.Process.Resume()
	if err == nil {
		p.count.set(true)
	}
	return err
}

func (p *processorProcess) PID() int { return processPID(p.Process) }

func (p *processorProcess) CPUTime() (user, system time.Duration) { return processCPUTime(p.Process) }

// endedWithoutAnswer tells a failure that says nothing about the hardware from
// one that FFmpeg reported: the time limit, a signal, or no start at all.
func endedWithoutAnswer(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return err != nil && ctx.Err() == context.DeadlineExceeded
	}
	if errors.Is(err, errHardwareCapacity) {
		return true
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return exit.ExitCode() < 0 || exit.ExitCode() >= 127
	}
	_, refused := errors.AsType[syscall.Errno](err)
	return refused
}

func (r hardwareRunner) Start(c Command) (Process, error) {
	return r.start(context.Background(), c)
}

func (r hardwareRunner) start(ctx context.Context, c Command) (Process, error) {
	return r.startUsing(ctx, c, r.Runner.Start)
}

func (r hardwareRunner) StartRTX(c Command) (Process, error) {
	start := r.Runner.Start
	if owner, ok := r.Runner.(RTXRunner); ok {
		start = owner.StartRTX
	}
	return r.startUsing(context.Background(), c, start)
}

func (r hardwareRunner) startUsing(ctx context.Context, c Command, start func(Command) (Process, error)) (Process, error) {
	started := time.Now()
	var res *hardwareReservation
	var release func()
	var err error
	if held := c.hardwareReservation; held != nil {
		switch {
		case ctx.Err() != nil:
			err = ctx.Err()
		case held.gate != r.gate:
			err = errHardwareCapacity
		default:
			err = held.borrow(c)
			if err == nil {
				res, release = held, held.returnBorrowed
			}
		}
	} else {
		res, err = r.gate.acquire(ctx, c, r.log)
		if res != nil {
			release = res.release
		}
	}
	if c.hardwareWait != nil {
		*c.hardwareWait = time.Since(started)
	}
	if err != nil {
		return nil, err
	}
	if r.channels != nil && !c.channelWork && softwareEncode(c) {
		// Charge before launch, so optional channel pictures start yielding
		// ahead of the first encoded picture. Never refuse or delay the encode.
		uncharge := r.channels.addOnDemand(c, softwareThreadBudget(c.hardwareLoad.width, c.hardwareLoad.height, runtime.GOMAXPROCS(0)))
		launch := start
		start = func(c Command) (Process, error) {
			p, err := launch(c)
			if p == nil {
				uncharge()
				return p, err
			}
			go func() { <-p.Done(); uncharge() }()
			return p, err
		}
	}
	if count := r.countProcessor(c); count != nil {
		launch := start
		start = func(c Command) (Process, error) {
			p, err := launch(c)
			if p == nil {
				count.end()
				return p, err
			}
			go func() { <-p.Done(); count.end() }()
			return &processorProcess{Process: p, count: count}, err
		}
	}
	p, err := start(c)
	if res == nil {
		return p, err
	}
	if p == nil {
		release()
		return nil, err
	}
	wrapped := &hardwareProcess{Process: p, reservation: res, done: make(chan struct{})}
	go func() {
		<-p.Done()
		release()
		close(wrapped.done)
	}()
	return wrapped, err
}

func (r hardwareRunner) Run(ctx context.Context, c Command) (err error) {
	if r.cutShort != nil {
		defer func() {
			// A card that films use can refuse a test, and FFmpeg reports that
			// like an ordinary no.
			refused := err != nil && c.hardwareProbe && besideViewers(ctx) && ctx.Err() == nil
			if refused || endedWithoutAnswer(ctx, err) {
				r.cutShort.Store(true)
			}
		}()
	}
	if besideViewers(ctx) {
		c.Background = true
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(besideViewersPause):
		}
	}
	res, err := r.gate.acquire(ctx, c, r.log)
	if err != nil {
		return err
	}
	defer res.release()
	return r.runReserved(ctx, c, res)
}

func (r hardwareRunner) runReserved(ctx context.Context, c Command, res *hardwareReservation) error {
	if count := r.countProcessor(c); count != nil {
		defer count.end()
	}
	err := r.Runner.Run(ctx, c)
	if left, ok := errors.AsType[*leftBehind](err); ok && res != nil {
		res.leaveBehind(left.gone)
	}
	return err
}

type hardwareProcess struct {
	Process
	reservation *hardwareReservation
	done        chan struct{}
}

func (p *hardwareProcess) Done() <-chan struct{} { return p.done }

func (p *hardwareProcess) Stop() {
	select {
	case <-p.Process.Done():
	default:
		p.Process.Stop()
	}
	<-p.done
}

func (p *hardwareProcess) PID() int { return processPID(p.Process) }

func processPID(p Process) int {
	if x, ok := p.(interface{ PID() int }); ok {
		return x.PID()
	}
	return 0
}

func (p *hardwareProcess) CPUTime() (time.Duration, time.Duration) { return processCPUTime(p.Process) }

func processCPUTime(p Process) (user, system time.Duration) {
	if x, ok := p.(interface {
		CPUTime() (time.Duration, time.Duration)
	}); ok {
		return x.CPUTime()
	}
	return 0, 0
}

func startHardwareCommand(ctx context.Context, r Runner, c Command) (Process, error) {
	if guarded, ok := r.(hardwareRunner); ok {
		return guarded.start(ctx, c)
	}
	return r.Start(c)
}

// highCPULoad is where the processor has no room left for another conversion, in percent.
const highCPULoad = 75

func (m *Manager) hasHardwareFallbackCPU() bool {
	return m.opts.cpuLoad != nil && m.opts.cpuLoad() < highCPULoad
}

// rateControlFailure reports an encode that the encoder's own rate control
// stopped: the device worked, but the run's rate settings could not be met.
// FFmpeg's QSV wrapper fails with "Invalid FrameType:0" when the Intel BRC
// returns an empty picture instead of overflowing the VBV buffer (#1741).
// That is a property of this run's rate plan and source, not a device fault,
// so nothing but this session leaves the GPU.
func rateControlFailure(s runSpec, stderr string) bool {
	if (hardwareInitCheck{device: true}).failed(stderr) {
		return false
	}
	return s.Accel.Name == AccelQSV && strings.Contains(strings.ToLower(stderr), "invalid frametype")
}

// Render nodes are Linux paths. Accept them on any host so the device key
// does not depend on where the code runs.
func absDevicePath(p string) bool {
	return strings.HasPrefix(p, "/") || filepath.IsAbs(p)
}
