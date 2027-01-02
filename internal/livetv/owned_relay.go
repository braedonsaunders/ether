package livetv

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/encguard"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
	"github.com/braedonsaunders/ether/internal/textclip"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// The relay (ffmpeg copy or conversion) also publishes onto an owned
// timeline. The ffmpeg session is only a producer: when its source stalls,
// when the session gives up, or when copy mode cannot cut a segment because
// keyframes stopped arriving, Ether replaces the producer (another source,
// or the same input re-encoded) and splices the result in with a
// discontinuity while slate keeps the client's playlist moving.

// localRelayOrigin reads a local relay session's playlist and segments.
type localRelayOrigin struct {
	hls  core.HLSSession
	name string
}

func (o *localRelayOrigin) label() string { return o.name }

func (o *localRelayOrigin) media(ctx context.Context) ([]byte, *url.URL, error) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/index.m3u8", nil).WithContext(ctx)
	if relay, ok := o.hls.(interface {
		ServeRelayPlaylist(http.ResponseWriter, *http.Request) error
	}); ok {
		if err := relay.ServeRelayPlaylist(rec, req); errors.Is(err, transcode.ErrTooManyTranscodes) {
			return nil, nil, fmt.Errorf("%w: %w", errOriginEnded, err)
		}
	} else {
		o.hls.ServePlaylist(rec, req)
	}
	if rec.Code != http.StatusOK {
		return nil, nil, fmt.Errorf("livetv: relay playlist status %d: %w", rec.Code, errOriginEnded)
	}
	return rec.Body.Bytes(), nil, nil
}

func (o *localRelayOrigin) get(ctx context.Context, uri string, _, _ int64) ([]byte, error) {
	name := uri
	if u, err := url.Parse(uri); err == nil {
		name = u.Path
	}
	n, ok := transcode.ParseSegmentName(name)
	if !ok {
		return nil, fmt.Errorf("livetv: unknown relay resource %q", name)
	}
	rec := httptest.NewRecorder()
	o.hls.ServeSegment(rec, httptest.NewRequest(http.MethodGet, "/"+strings.TrimPrefix(name, "/"), nil).WithContext(ctx), n)
	if rec.Code != http.StatusOK && rec.Code != http.StatusPartialContent {
		return nil, fmt.Errorf("livetv: relay segment %d status %d", n, rec.Code)
	}
	// The timeline keeps the segment long after this request. A recorder
	// grown in chunks can otherwise retain almost twice the media size.
	data := rec.Body.Bytes()
	if cap(data) == len(data) {
		return data, nil
	}
	segment := make([]byte, len(data))
	copy(segment, data)
	return segment, nil
}

type relayProducer struct {
	provider     providerTracker
	providerFeed atomic.Pointer[steadyFeed]
	shared       bool
	s            *Service
	tl           *ownedTimeline
	log          *slog.Logger
	sess         atomic.Pointer[session]
	caps         core.ClientCaps // the relay's output capabilities

	launchMu         sync.Mutex // serializes replacement with background overlap startup
	mu               sync.Mutex
	hls              core.HLSSession
	cancel           context.CancelFunc
	info             core.MediaInfo // the current source's probe
	dec              core.Decision
	cut              time.Duration
	gen              int
	ingest           *hlsIngest
	escalated        bool
	copyFirst        bool
	renewalPositions relaySourcePositions // retained across failed renewal attempts in the run loop
	// hedge is a re-encode started beside a copy producer that is slow to
	// cut its first segment; whichever cuts first becomes the producer.
	hedge *relayHedge
	// damageTrial is a re-encode started beside a damaged copy (mu); noConverter,
	// that one did not keep up and no other is asked for (mu).
	damageTrial *damageOverlap
	noConverter bool
	// overlap is a producer started on the input's new format the moment
	// the tap saw its program change, before the old producer could cut a
	// mislabeled segment; formatGen is the program generation in use.
	overlap   *relayHedge
	formatGen uint64
	// steady is a Steady hand-off feed that replaced the relay; steadyReady
	// one waiting for the run loop to splice it in.
	steady        SteadyFeed
	steadyReady   SteadyFeed
	steadyClass   string
	steadyBusy    bool
	steadyRetryAt time.Time
	// steadyLesser: the feed's picture is smaller than the source's, so it is
	// taken only when the viewer would see the reconnect screen.
	steadyLesser bool
	// endWait ends the run loop's wait for the producer's playlist.
	endWait context.CancelFunc
	// churnAt and slateRuns are the run loop's own (no lock).
	churnAt   []time.Time
	slateRuns int
	producing atomic.Bool
	// pieces are the lengths of the last few pieces cut, pieceNext the oldest of
	// them (run loop only); gop is the input's distance between full pictures, as
	// far as it was known when the producer started.
	pieces    [8]time.Duration
	pieceNext int
	// openingLead is set while the reader runs ahead only for the first list.
	openingLead bool
	gop         time.Duration
	// openingBusy lets the tune deadline report local encoder admission.
	openingBusy    atomic.Bool
	retriedEncoder bool // one early restart until a picture arrives (run loop)
	// web is a relay a web page watches (webPlayer), from its start to its end: it gets
	// no damaged segment. Its viewers are all of that sort (relayOutputKey).
	web bool
	// damaged is set when copy segments failed their decode check: the
	// source is delivering damage copy passes straight to the player.
	damaged atomic.Bool
	// damageRetryAt is when a copy that no encoder could take over is looked at for damage
	// again (mu).
	damageRetryAt time.Time
	// badSegments counts the damaged copy segments in a row, badMedia is
	// their length (run loop only).
	badSegments int
	badMedia    time.Duration
	// missed: a web page did not get the copy segment before this one (run loop only).
	missed bool
	// torn is how often packets of the picture had been missing in the input at the last
	// piece (run loop only).
	torn int64
	// description is the last one (sequence and picture headers) the copied stream brought.
	// Pieces that bring none of their own are judged with it.
	description []byte
	// overlong is set when a cut outlasted the target for a player that takes
	// none of those (run loop only).
	overlong bool
	// stopsAtDamage: see stopsAtDamage. heldFrom is where the first damaged piece kept
	// from such a player begins, for the encoder that takes over.
	stopsAtDamage bool
	heldFrom      *pieceStart
	// encodeFrom is where the encoder that takes over from a copy begins; nil is
	// where the copy stopped reading (run loop only).
	encodeFrom *pieceStart
	// tooLong is the length of a cut that was too long to air, until the run
	// loop has looked at it (run loop only).
	tooLong time.Duration
	// reformat holds the source's new format when copy output stopped
	// matching its own PMT; the producer reopens on the new format.
	reformat      *mediaFormat
	reopened      time.Time
	created       time.Time // immutable
	startedAt     time.Time
	inputFrom     time.Time // this encoder may start reading before adoption
	progress      time.Time
	leftCard      bool // see noteLeftCardLocked
	openedMedia   bool // true once the current producer published an aligned segment
	droppedSkewed int  // unaligned opening segments dropped for the current producer
	closed        bool
	firstExit     error // first encoder failure before the timeline opens
}

// bind points the producer at the published session after a staged tune.
func (p *relayProducer) bind(ss *session) { p.sess.Store(ss) }

// relayTargetFloor is the cut itself: an Apple player reloads a changed
// live playlist only once per target duration, so a target longer than the
// segments delivers each one late. Copy cuts at the first source keyframe
// after the cut, and the first segments' real lengths raise the target for a
// longer GOP.
func relayTargetFloor(cut time.Duration) time.Duration {
	return cut
}

// startOwnedRelay starts the first relay producer and its timeline.
func (s *Service) startOwnedRelay(ctx context.Context, ss *session, info core.MediaInfo, caps core.ClientCaps, dec core.Decision, cut time.Duration) (*ownedLease, error) {
	if !ss.ephemeral && !ss.caps.LiveRecoveryEncode && ss.info.Channel.Kind == "iptv" {
		return s.acquireOwnedRelay(ctx, ss, info, caps, dec, cut)
	}
	p := s.newRelayProducer(ss, info, caps, dec, cut)
	if err := p.start(ctx, info, dec, cut, false, true); err != nil {
		return nil, err
	}
	return s.runRelay(ss, p), nil
}

// relayStartWait bounds how long an owned relay timeline holds its first
// playlist while gathering enough startup depth (at least two segments and
// ~2x target) so a player does not stall on a single short opening segment.
const relayStartWait = 6 * time.Second

const browserOpeningSegments = 3

// startPairLimit is how long after the app's call the first playlist may still
// wait for a second segment. An app that hears nothing for longer gives the start up.
const startPairLimit = 12 * time.Second

// plexAppleLook is how often Plex on Apple TV asks for a running list, whatever
// target the list names.
const plexAppleLook = 6 * time.Second

// plexAppleOpening is the picture its first list holds: enough until the second look,
// and half a second for that look's answer.
const plexAppleOpening = plexAppleLook + 500*time.Millisecond

func plexOnApple(caps core.ClientCaps) bool {
	return caps.Protocol == "plex" && transcode.AppleClient(caps) && !browserRelayStartup(caps) && !caps.AppleBrowserHLS
}

// Match the official player identities used by the Plex live tune.
func plexOnAppleTV(caps core.ClientCaps) bool {
	product := strings.TrimSpace(caps.Product)
	return plexOnApple(caps) && (strings.EqualFold(product, "Plex for Apple TV") ||
		(strings.EqualFold(product, "Plex") && strings.EqualFold(strings.TrimSpace(caps.Platform), "tvOS")))
}

func (s *Service) newRelayProducer(ss *session, info core.MediaInfo, caps core.ClientCaps, dec core.Decision, cut time.Duration) *relayProducer {
	c := ss.info.Channel
	log := s.sessionLog(ss).With("owned", "relay")
	// A relay delivers in bursts (an HLS input arrives a provider segment
	// at a time; ffmpeg encodes it at many times real time) and starts
	// from the input's backlog. Publishing at real time from a reserve of
	// at least two segments turns bursts into a steady playlist, and the
	// backlog primes the channel's stability reserve.
	tl := newOwnedTimeline(ss.info.ID, log, nil, max(s.stabilityReserve(c), 2*cut), s.slateFor(c))
	policy := s.latencyPolicy()
	tl.windowSpan, tl.startBehind = policy.PlaylistWindow(), policy.TargetLatency()
	// Ether cut these segments, so their media time is made the session's:
	// a dropped opening cut or a restarted producer must not leave the
	// first published segment's media seconds away from its playlist place.
	tl.rebaseMedia = true
	output := liveRelayInfo(info, dec)
	container := "ts"
	if dec.Container == transcode.ContainerFMP4 {
		container = "fmp4"
	}
	tl.setHint(slateProfileFromInfo(c.ID, &output, container))
	target := relayTargetFloor(cut)
	if dec.VideoCopy {
		if keyframeRelayOpening(info) {
			target = s.relayCopyTarget(ss, info, cut)
		} else if info.Container == "hls" {
			h, _ := s.inputHealth(ss)
			target = max(target, hlsCopyTarget(h, cut))
		}
	}
	tl.expectStart(2, target)
	tl.startMinMedia = 2 * cut
	tl.startMedia = max(2*cut, 4*time.Second)
	tl.startWait = relayStartWait
	// Chrome's native HLS player (Vela web on a plain-http origin, a bare
	// <video>) fails a live playlist that first lists fewer than three
	// segments (DEMUXER_ERROR_COULD_NOT_PARSE, "Segment queue never had any
	// data"), however soon it grows; RFC 8216 likewise starts a live client
	// three target durations from the end. A relay racing through an HLS
	// input's backlog has three in hand within moments, so its first
	// playlist waits for them, even when one long copy GOP already covers
	// the startup media. A real-time producer keeps the bounds above.
	tl.startAheadSegs = browserOpeningSegments
	keyframeOpening := keyframeRelayOpening(info)
	if keyframeOpening {
		tl.startMinMedia, tl.startMedia = 0, 0
		tl.startSegs, tl.startAheadSegs = 1, 0
		tl.startBurstSegments = browserOpeningSegments
		if caps.Protocol == "vela" && dec.Container == transcode.ContainerFMP4 {
			// The short keyframe-aligned opening fragments can add up
			// to less than one normal cut. Give Vela one cut's worth
			// of media before placing it at the live edge.
			tl.startMinMedia, tl.startMedia = cut, cut
		}
		if opensBeforeItsPlaylist(caps) && !leavesStillPlaylist(caps) && !browserRelayStartup(caps) && !velaInTheBrowser(caps) {
			tl.startPair = max(2*cut, 4*time.Second)
			if began := ss.info.StartedAt; !began.IsZero() {
				tl.startPairEnd = began.Add(startPairLimit)
			}
		}
	}
	// The tune's answer waits for this, never the list itself: Apple's player hangs on a
	// first list that takes a target to come.
	switch {
	case plexOnAppleTV(caps):
		tl.startHold, tl.startWait, tl.look = plexAppleOpening, plexAppleOpening, plexAppleLook
	// Other native Plex players on Apple devices start with the first piece.
	case !dec.VideoCopy && leavesStillPlaylist(caps) && !plexOnApple(caps):
		// The encoder opens with pieces of a quarter second. On one of those this player
		// starts late or not at all.
		tl.startHold, tl.startWait = cut, cut+time.Second
	}
	if tl.startHold > 0 {
		if began := ss.info.StartedAt; !began.IsZero() {
			tl.startHoldEnd = began.Add(startPairLimit)
		}
	}
	p := &relayProducer{s: s, tl: tl, log: log, caps: caps, info: info, dec: dec, cut: cut, copyFirst: ss.copyFirst, created: time.Now(), web: webPlayer(caps), stopsAtDamage: stopsAtDamage(caps)}
	tl.leavesStill.Store(leavesStillPlaylist(caps))
	p.updateOutputDeadline(info, dec)
	p.bind(ss)
	tl.producing = p.producing.Load
	tl.inputHealth = func() (UpstreamHealth, bool) { return p.s.inputHealth(p.sess.Load()) }
	p.ingest = newHLSIngest(tl, nil, log, 0, 2)
	p.ingest.live = true
	p.ingest.ownTarget = keyframeRelayOpening(info)
	p.ingest.accept = p.accept
	p.ingest.split = p.split
	p.ingest.copyFits = p.copyFits
	return p
}

func keyframeRelayOpening(info core.MediaInfo) bool {
	return info.Container == "mpegts" && info.Video() != nil
}

// stopsAtDamage reports a player that does not get over a copied piece whose pictures miss
// their references: it gives the channel up, tunes it anew and stays still. Such a player
// gets no damaged piece. A web page's player is another matter (webPlayer).
func stopsAtDamage(caps core.ClientCaps) bool { return plexOnAppleTV(caps) }

// startsAtListHead reports a player that begins with the first piece a live list holds,
// whatever start the list names.
func startsAtListHead(caps core.ClientCaps) bool { return plexOnAppleTV(caps) }

// opensBeforeItsPlaylist reports an app that opens the channel with a call of its
// own and gets the playlist's address afterwards. An app that knows only a link
// waits for the playlist in its player, which gives a silent answer up early. Only
// apps whose patience with that call was measured are named here.
func opensBeforeItsPlaylist(caps core.ClientCaps) bool {
	return caps.Protocol == "vela" || caps.Protocol == "jellyfin"
}

// velaInTheBrowser is Vela's own player on a web page. It skips to the end of what
// the first playlist holds, so a second segment brings it nothing but a later picture.
func velaInTheBrowser(caps core.ClientCaps) bool {
	return caps.Protocol == "vela" && strings.EqualFold(caps.Platform, "web")
}

// webPlayer is a player on a web page: Jellyfin's, Emby's, Plex's, Vela's or the console's
// preview. The browser's decoder stops for good at a picture that points at one a damaged
// input has lost, where a TV's draws something and goes on.
func webPlayer(caps core.ClientCaps) bool {
	return velaInTheBrowser(caps) || slices.ContainsFunc([]string{"Jellyfin Web", "Emby Web", "Plex Web", previewCaps.Product}, func(product string) bool {
		return strings.EqualFold(caps.Product, product)
	})
}

// ownedDASHReload is minimumUpdatePeriod in serveOwnedDASH.
const ownedDASHReload = 2 * time.Second

// browserOpening keeps Chrome's three-segment HLS rule for every viewer
// except Plex Web playing a copied fMP4 relay through DASH. Waiting for
// three six-second cuts there would exhaust the entire tune budget.
// A single long cut can start playback once the next is far enough along
// to arrive a manifest refresh and a transfer before the first runs out.
func (l *ownedLease) browserOpening(ctx context.Context, caps core.ClientCaps) int {
	if l.relay == nil || caps.NativeBrowserLiveHLS || caps.AppleBrowserHLS ||
		!strings.EqualFold(caps.Product, "Plex Web") || !broadcastUsesFMP4(caps) {
		return browserOpeningSegments
	}
	t := l.tl
	t.requestOpeningWindow(browserOpeningSegments)
	for {
		t.mu.Lock()
		n := len(t.window)
		if !t.copyOutputDeadline || t.err != nil || n >= browserOpeningSegments {
			t.mu.Unlock()
			return browserOpeningSegments
		}
		changed := t.notify
		var wait <-chan time.Time
		if n > 0 && t.window[0].ext == "m4s" && !t.window[0].slate && t.window[0].dur >= historyKeyframeGap {
			left := handOver(ownedDASHReload, 0) - t.now().Sub(t.lastAt)
			if n > 1 || left <= 0 {
				t.mu.Unlock()
				return 1
			}
			wait = time.After(left)
		} else if n > 0 {
			t.mu.Unlock()
			return browserOpeningSegments
		}
		t.mu.Unlock()
		select {
		case <-changed:
		case <-wait:
		case <-ctx.Done():
			return browserOpeningSegments
		}
	}
}

func browserRelayStartup(caps core.ClientCaps) bool {
	return caps.NativeBrowserLiveHLS || strings.EqualFold(caps.Product, "Plex Web")
}

func (p *relayProducer) updateOutputDeadline(info core.MediaInfo, dec core.Decision) {
	guardEncoded := p.caps.Protocol == "vela" && dec.EncodesVideo(info) && !browserRelayStartup(p.caps)
	holdCopyCut := dec.Container == transcode.ContainerFMP4 && !p.copyFirst && dec.VideoCopy
	p.tl.setRelayOutputDeadline(guardEncoded, dec.VideoCopy, holdCopyCut)
}

// runRelay starts publishing; the lease's release stops the producer.
func (s *Service) runRelay(ss *session, p *relayProducer) *ownedLease {
	base := ss.ctx
	if base == nil {
		base = s.serviceContext()
	}
	runCtx, stop := context.WithCancel(base)
	s.enableOwnedTimeshift(p.tl, ss.info.Channel)
	p.tl.stopRecovery = stop
	if p.tl.guardOutputDeadline || p.dec.VideoCopy {
		p.tl.warmSlate()
	}
	closeProducer := sync.OnceFunc(p.close)
	go p.tl.run(runCtx)
	go func() {
		p.run(runCtx)
		closeProducer()
	}()
	return &ownedLease{tl: p.tl, relay: p, provider: p.servingProvider, release: func() {
		stop()
		closeProducer()
	}}
}

// start keeps the previous producer until its replacement is ready, unless
// the transcode limit requires releasing its slot to start the replacement.
// newFormat joins the input at the oldest buffered keyframe of its current
// format. discard drops queued media from the previous producer.
func (p *relayProducer) start(ctx context.Context, info core.MediaInfo, dec core.Decision, cut time.Duration, newFormat, discard bool) error {
	p.launchMu.Lock()
	defer p.launchMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	p.mu.Lock()
	closed := p.closed
	p.mu.Unlock()
	if closed {
		return core.ErrNotFound
	}

	original := dec
	dec = p.keepPicture(info, dec)
	launch, err := p.launch(ctx, info, dec, cut, newFormat)
	// A copy has no encoder to give back.
	if errors.Is(err, transcode.ErrTooManyTranscodes) && ctx.Err() == nil && !p.copying() && p.retireForReplacement() {
		launch, err = p.launch(ctx, info, dec, cut, newFormat)
	}
	// A compatible copy is still available if the encoder cannot start.
	if err != nil && ctx.Err() == nil && original.VideoCopy && !dec.VideoCopy {
		dec = original
		launch, err = p.launch(ctx, info, dec, cut, newFormat)
	}
	if err != nil {
		return err
	}
	if err := p.adoptLaunch(launch, info, dec, cut, discard); err != nil {
		return err
	}
	if g := p.s.sessionGrant(p.sess.Load()); g != nil {
		p.provider.set(g.provider)
	}
	return nil
}

// noteLeftCardLocked keeps a channel whose card gave no picture back with the processor
// for as long as this relay runs. The next start of the channel takes the card again.
func (p *relayProducer) noteLeftCardLocked(hls core.HLSSession) {
	if left, ok := hls.(interface{ LeftCard() bool }); ok && left.LeftCard() {
		p.leftCard = true
	}
}

func (p *relayProducer) copying() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hls != nil && p.dec.VideoCopy
}

func (p *relayProducer) retireForReplacement() bool {
	p.mu.Lock()
	old, stop := p.hls, p.cancel
	if old == nil {
		p.mu.Unlock()
		return false
	}
	p.rememberOpeningFailureLocked()
	p.noteLeftCardLocked(old)
	p.hls, p.cancel = nil, nil
	hedge, overlap := p.hedge, p.overlap
	p.hedge, p.overlap = nil, nil
	p.mu.Unlock()

	stop()
	old.Close()
	hedge.close()
	overlap.close()
	return true
}

func (p *relayProducer) servingProvider() *providerChange {
	return steadyProvider(p.providerFeed.Load(), p.provider.current.Load())
}

type relayLaunch struct {
	id        string
	hls       core.HLSSession
	cancel    context.CancelFunc
	inputFrom time.Time
}

// launch starts a relay session on the session's current input without
// making it the producer.
func (p *relayProducer) launch(ctx context.Context, info core.MediaInfo, dec core.Decision, cut time.Duration, newFormat bool) (relayLaunch, error) {
	return p.launchFrom(ctx, p.sess.Load(), info, dec, cut, newFormat)
}

func (p *relayProducer) launchFrom(ctx context.Context, ss *session, info core.MediaInfo, dec core.Decision, cut time.Duration, newFormat bool) (relayLaunch, error) {
	input, err := p.s.relayInput(ss)
	if newFormat {
		input, err = p.s.relayInputFormat(ss)
	}
	if err != nil {
		return relayLaunch{}, err
	}
	p.mu.Lock()
	p.noteLeftCardLocked(p.hls)
	withoutCard := p.leftCard
	p.gen++
	id := "livetv-" + ss.info.ID
	if p.gen > 1 {
		id = fmt.Sprintf("livetv-%s-%d", ss.info.ID, p.gen)
	}
	p.mu.Unlock()
	// An HLS input on a reserve-trimmed grant starts at the reserve depth:
	// the relay races through that backlog and the timeline holds it.
	hlsInput := info.Container == "hls"
	backlog := hlsInput && !newFormat && p.s.stabilityReserve(ss.info.Channel) > 0
	if g := p.s.sessionGrant(ss); g != nil {
		g.ownedRelay.Store(true)
		backlog = backlog || g.renewalBacklog.Load() && !newFormat
	}
	if hlsInput {
		// FFmpeg cannot follow a provider's program change inside one run:
		// a new encoder's PIDs become new streams the run never mapped, so
		// it stops cutting (Pluto: "New video stream with index 4", then
		// slate). The relay ends each run's playlist at the next
		// discontinuity; the session's next run resumes exactly there.
		if g := p.s.sessionGrant(ss); g != nil {
			g.splitPrograms.Store(true)
		}
	}
	from := time.Now()
	hls, cancel, err := p.s.startOwnedHLS(ctx, ss, core.HLSRequest{
		SessionID: id, InputURL: input, LiveInput: true, OwnedRelay: true, LiveFromBacklog: backlog,
		LiveInputGiven: p.s.inputGiven(ss), WithoutCard: withoutCard,
		LiveEndOnEOF: hlsInput, Info: info, Decision: dec, SegmentDuration: cut, MultiviewGroup: ss.caps.MultiviewGroup,
		LiveKeyframeInput:   keyframeRelayOpening(info),
		LiveKeyframeOpening: id == "livetv-"+ss.info.ID && keyframeRelayOpening(info),
		RelayCopyChunks:     p.usesRelayCopyChunks(info, dec),
	})
	return relayLaunch{id, hls, cancel, from}, err
}

func (p *relayProducer) usesRelayCopyChunks(info core.MediaInfo, dec core.Decision) bool {
	return !p.copyFirst && info.Video() != nil && info.Container == "hls" &&
		dec.VideoCopy && dec.Container == transcode.ContainerFMP4 && !dec.ConvertDolbyVision
}

// adoptLaunch makes a started relay session the producer. Its first segment is
// spliced in with a discontinuity unless it is the first producer. A
// planned splice keeps old media already queued on the timeline.
func (p *relayProducer) adoptLaunch(launch relayLaunch, info core.MediaInfo, dec core.Decision, cut time.Duration, discard bool) error {
	id, hls, cancel := launch.id, launch.hls, launch.cancel
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		cancel()
		hls.Close()
		return core.ErrNotFound
	}
	old, oldCancel := p.hls, p.cancel
	steady := p.steady
	p.steady = nil
	trial := p.damageTrial
	p.damageTrial = nil
	p.providerFeed.Store(nil)
	p.rememberOpeningFailureLocked()
	p.noteLeftCardLocked(old)
	p.hls, p.cancel, p.info, p.dec, p.cut = hls, cancel, info, dec, cut
	p.reformat = nil
	p.openedMedia, p.droppedSkewed = false, 0
	if p.web {
		// Another producer, perhaps another programme: it is judged afresh.
		p.damaged.Store(false)
		p.badSegments, p.badMedia, p.description = 0, 0, nil
		p.missed = false
		if dec.VideoCopy {
			p.escalated = false // a copy again, with all its checks
		}
	}
	p.startedAt = time.Now()
	p.inputFrom = launch.inputFrom
	p.tl.producerStarted(p.startedAt)
	p.tl.setPicture(info, dec)
	p.updateOutputDeadline(info, dec)
	p.gop = 0
	if ss := p.inputSession(); p.s != nil && ss != nil && dec.VideoCopy && keyframeRelayOpening(info) {
		p.gop = p.s.relayCopyGOP(ss, info)
	}
	p.setHandOverLocked(0)
	origin := &localRelayOrigin{hls: hls, name: id}
	if p.ingest.origin == nil {
		p.ingest.origin = origin
	} else {
		p.ingest.rebase(origin)
		if discard {
			p.tl.splice(true)
		}
	}
	p.mu.Unlock()
	if trial != nil {
		p.damaged.Store(false)
		trial.end()
	}
	if old != nil {
		oldCancel()
		closeReplaced(old)
	}
	if steady != nil {
		steady.Close()
	}
	p.log.Info("owned relay producer started", "producer", id, "video_copy", dec.VideoCopy, "audio_copy", dec.AudioCopy, "container", dec.Container, "video_codec", dec.VideoCodec)
	return nil
}

// handOver is how much media the app of a copied channel is to have in hand. It asks
// for the list again after a target, and by then the next piece must be in it, which
// can't be handed out before its end has come. What the provider sent ahead covers
// that; kept back in Ether it would only cover it once the app has run dry.
func handOver(target, piece time.Duration) time.Duration { return target + piece + time.Second }

// inputSession is the session whose input the producer reads.
func (p *relayProducer) inputSession() *session {
	ss := p.sess.Load()
	if ss != nil {
		if owner := ss.sharedInput.Load(); owner != nil {
			return owner
		}
	}
	return ss
}

// setHandOverLocked lets the reader of the input and the playlist run ahead by whole
// pieces of the given length while the picture is copied. An encoder cuts where it
// likes and needs none of it. Nor does a 4K HEVC copy: under its target of 11 s and
// more that would be so many pieces at once that some are lost before anybody looks.
func (p *relayProducer) setHandOverLocked(cut time.Duration) {
	ss := p.inputSession()
	if p.s == nil || ss == nil {
		return
	}
	g := p.s.sessionGrant(ss)
	var lead time.Duration
	pieces := 0
	if p.dec.VideoCopy && keyframeRelayOpening(p.info) && !transcode.HEVC4K(p.info) {
		// One late full picture must not empty the store into the app for good.
		piece := cut
		if piece == 0 {
			piece = p.gop
		}
		piece = min(piece, relayCopyTargetLimit)
		look := p.tl.expectedTarget()
		if plexOnAppleTV(p.caps) {
			look = max(look, plexAppleLook)
		}
		lead = handOver(look, piece)
		if browserRelayStartup(p.caps) {
			// These players only get a list that holds this many.
			lead = max(lead, browserOpeningSegments*piece+time.Second)
		}
	}
	if g != nil {
		ahead := lead
		p.openingLead = false
		if p.dec.VideoCopy && transcode.HEVC4K(p.info) && plexOnAppleTV(p.caps) && !p.tl.started() {
			// The first list waits for this much. What was sent already is not to
			// take its time once more; from the list on the 4K reader stays close.
			p.openingLead = true
			ahead = plexAppleOpening + max(p.cut, min(p.gop, relayCopyTargetLimit))
		}
		g.handOver.Store(int64(ahead))
		g.mu.Lock()
		tap := g.tap
		g.mu.Unlock()
		if lead > 0 && cut > 0 && tap != nil {
			pieces = tap.wholePieces(g, time.Second)
		}
	}
	p.tl.setHandOver(lead, pieces)
}

// replacedCloseWait is how long a new producer waits for the end of the old one.
const replacedCloseWait = 250 * time.Millisecond

// closeReplaced ends a producer whose place is taken. Its ffmpeg can hang for seconds
// in a write to a disk that stands still, and can't be ended before that is through;
// a viewer who waits for the first picture of the new one doesn't wait for it.
func closeReplaced(old core.HLSSession) {
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		_ = old.Close()
	}()
	timer := time.NewTimer(replacedCloseWait)
	defer timer.Stop()
	select {
	case <-ended:
	case <-timer.C:
	}
}

func (p *relayProducer) close() {
	p.noteRelayEnd()
	p.mu.Lock()
	p.closed = true
	hls, cancel := p.hls, p.cancel
	p.rememberOpeningFailureLocked()
	p.hls, p.cancel = nil, nil
	hedge, overlap := p.hedge, p.overlap
	p.hedge, p.overlap = nil, nil
	trial := p.damageTrial
	p.damageTrial = nil
	steady, ready := p.steady, p.steadyReady
	p.steady, p.steadyReady = nil, nil
	p.mu.Unlock()
	hedge.close()
	trial.end()
	overlap.close()
	for _, f := range []SteadyFeed{steady, ready} {
		if f != nil {
			f.Close()
		}
	}
	if cancel != nil {
		cancel()
	}
	if hls != nil {
		hls.Close()
	}
}

// split cuts a segment that would round above the playlist's fixed target
// at its inner keyframes. A reconnect splice leaves irregular keyframe
// spacing, so a copy cut can land up to a GOP late.
func (p *relayProducer) split(seg *ownedSegment) []*ownedSegment {
	limit := p.tl.targetDuration()
	if limit <= 0 {
		limit = p.cut
	}
	if seg.ext != "ts" || segmentHLSTarget(seg.dur) <= limit {
		return []*ownedSegment{seg}
	}
	parts := splitTS(seg.data, limit)
	if len(parts) < 2 {
		return []*ownedSegment{seg}
	}
	out := make([]*ownedSegment, 0, len(parts))
	for i, data := range parts {
		part := *seg
		part.data = data
		part.disc = seg.disc && i == 0
		part.dur = seg.dur / time.Duration(len(parts))
		if span, ok := tsVideoSpan(data); ok {
			part.dur = span
		}
		out = append(out, &part)
	}
	p.log.Info("owned relay split an overlong segment at its keyframes", "duration", seg.dur, "parts", len(out), "target", limit)
	return out
}

const (
	openingAVSkewLimit  = 350 * time.Millisecond
	maxOpeningSkewDrops = 2
)

// openingSkewReason checks a producer's opening segment before publication so
// an unaligned first segment (missing audio/video, non-keyframe start, or
// large A/V PTS skew from staggered/demuxed inputs) is held off the playlist.
func (p *relayProducer) openingSkewReason(seg *ownedSegment, dropped int) string {
	var a avAlignment
	switch seg.ext {
	case "ts":
		a = tsOpeningAVAlignment(seg.data)
	case "m4s":
		if seg.mapRes != "" && p.tl != nil {
			if r, ok := p.tl.resource(seg.mapRes); ok {
				a = fmp4OpeningAVAlignment(r.data, seg.data)
			}
		}
	}
	if !a.known {
		return ""
	}
	if !a.hasVideo {
		return "missing video"
	}
	if !a.hasAudio {
		limit := maxOpeningSkewDrops
		if p.s == nil {
			limit = 1
		} else if h, ok := p.s.inputHealth(p.sess.Load()); !ok || h.Kind != "hls" {
			limit = 1
		}
		if dropped < limit {
			return "missing audio"
		}
		return ""
	}
	if !a.videoKeyOpen {
		return "non-keyframe opening"
	}
	if a.skew > openingAVSkewLimit {
		return fmt.Sprintf("a/v skew %s", a.skew.Round(time.Millisecond))
	}
	return ""
}

// relayCopyCadence estimates the longest cut from the current input. HLS
// provider segments can span several GOPs, so use the provider cadence once
// a real relay cut indicates that the muxer is following those boundaries.
func relayCopyCadence(h UpstreamHealth, cutDur time.Duration) time.Duration {
	if h.Kind == "hls" && (cutDur <= 0 || cutDur+500*time.Millisecond < h.copyTypicalCadence) {
		return 0
	}
	// Bound speculative delay and target inflation. Actual opening cuts
	// also contribute to the target.
	return min(h.copyCadence, 2*relayStartWait)
}

// HLS arrives in bursts at the provider's segment cadence. A short first
// relay cut can come from the initial backlog even when later cuts follow
// that longer cadence. Budget for it before publishing the fixed target.
func hlsCopyTarget(h UpstreamHealth, cut time.Duration) time.Duration {
	if h.Kind != "hls" || h.copyTypicalCadence <= cut {
		return cut
	}
	// Provider durations can be nominal while the muxed cut includes
	// an extra frame. Leave room for that before rounding up.
	cadence := min(h.copyCadence+100*time.Millisecond, relayCopyTargetLimit)
	return time.Duration((cadence+time.Second-1)/time.Second) * time.Second
}

// accept vets codec, picture integrity and the HLS target before a cut airs.
func (p *relayProducer) accept(seg *ownedSegment) bool {
	// A copy can retain a stale PMT. A new HLS programme can also have
	// a correct PMT but a sound change the running player cannot take.
	if seg.format.mislabeled || (len(seg.format.audio) == 1 && p.runningAudio().codecChanged(seg.format.audio[0].codec)) {
		p.description = nil
		p.mu.Lock()
		if p.reformat == nil || !p.reformat.fromInput {
			f := seg.format
			p.reformat = &f
		}
		p.mu.Unlock()
		if p.log != nil {
			p.log.Warn("owned relay needs to reopen for a changed audio format", "payload", seg.format.String())
		}
		return false
	}
	p.mu.Lock()
	copied := p.dec.VideoCopy
	copyMode := copied && !p.escalated
	cut := p.cut
	opened := p.openedMedia
	dropped := p.droppedSkewed
	p.mu.Unlock()
	// Some players get no damaged segment of a copy (webPlayer, stopsAtDamage). Once the
	// copy is to end, nothing more of it is listed: it isn't looked at any more.
	without := p.web || p.stopsAtDamage
	if without && copyMode && !p.copyFirst && p.damaged.Load() {
		return false
	}
	var piece [][]byte
	goesOn := false // from a segment the page did not get
	if copyMode && !p.copyFirst && seg.ext == "ts" && !p.damaged.Load() && damageCheckable(seg.format) {
		if !opened && dropped == 0 || seg.disc {
			p.description = nil // another stream
		}
		piece = p.judged(seg)
		// Only a segment that brings its own description, judged alone, stands without it.
		goesOn = p.missed && len(piece) != 1
	} else {
		p.description = nil
	}
	if !opened && dropped < maxOpeningSkewDrops {
		reason := p.openingSkewReason(seg, dropped)
		if reason == "" && dropped > 0 && len(piece) > 1 {
			reason = "its picture description went with the segment before"
		}
		if reason != "" {
			p.mu.Lock()
			p.droppedSkewed++
			n := p.droppedSkewed
			p.mu.Unlock()
			if p.log != nil {
				p.log.Warn("owned relay dropped unaligned opening segment", "reason", reason, "duration", seg.dur, "dropped", n)
			}
			return false
		}
	}
	torn := p.tornSince()
	if copyMode && !p.copyFirst && !p.damaged.Load() && p.s != nil {
		var damaged bool
		var detail string
		if goesOn {
			damaged, detail = true, "it goes on from a segment the page did not get"
		} else if piece != nil {
			damaged, detail = p.s.segmentDamaged(damageCheckWait(p.web, seg.dur), piece...)
		}
		// ffmpeg leaves a picture out that misses packets, so the piece looks sound to the
		// decoder. The input counted them. That runs ahead of the pieces, so it says nothing
		// about those a channel opens with.
		missing := !damaged && torn && opened
		if missing {
			damaged, detail = true, "packets of the picture were missing in the input"
		}
		if !damaged {
			p.badSegments, p.badMedia = 0, 0
		} else {
			// A connection can join mid-GOP, ahead of the parameter sets.
			// Give subsequent opening cuts a chance before escalating.
			p.badSegments++
			p.badMedia += seg.dur
			// While nothing is shown yet an encoder still has to bring the first picture
			// within this start. Behind a sound piece the picture is on its way.
			late := !opened && !p.tl.started() && time.Since(p.created)+seg.dur > iptvStartFloor/2
			if !opened && dropped < maxOpeningSkewDrops && !late {
				p.mu.Lock()
				p.droppedSkewed++
				p.mu.Unlock()
				p.log.Warn("owned relay skipped a damaged opening segment", "detail", detail)
				return false
			}
			if p.log != nil {
				p.log.Warn("owned relay copy segment carries input damage", "duration", seg.dur, "in_a_row", p.badSegments, "detail", detail)
			}
			p.missed = p.web
			// A player gets over a damaged segment. Leaving copy costs it
			// more: a new picture format, and the decoder of some TV boxes
			// stops at that for good. Only a picture that stays broken goes
			// to a re-encode, which conceals; that segment stays off the
			// playlist. Before the start nobody has a picture yet: there three
			// are enough, however short, or one that leaves too little time.
			// A web page stands still for every segment it does not get, and the watchdog
			// does not see that: on a running channel two in a row end its copy, however short.
			after := brokenAfterSegments
			if p.web && p.tl.started() {
				after = 2
			}
			// What the decoder found wanting, this player does not get over even once. A
			// count of the input's packets alone does not say which piece lacks them.
			first := p.stopsAtDamage && !missing && p.tl.started()
			if first {
				after = 1
			}
			p.mu.Lock()
			rests := time.Now().Before(p.damageRetryAt)
			p.mu.Unlock()
			if late || p.badSegments >= after && (p.web || first || !p.tl.started() || p.badMedia >= brokenAfterSegments*cut) {
				if rests {
					p.badSegments, p.badMedia = 0, 0
				} else {
					p.damaged.Store(true)
					if first {
						p.heldFrom = p.pieceBack(p.ingest.offered)
						return false
					}
					// A running copy goes on until the encoder has caught up, so this
					// piece stays in it.
					if !missing && !p.keepsDamaged() {
						return false
					}
				}
			}
			// A web page's player stops for good at such a segment, so it goes without: the
			// copy goes on behind it. That holds, too, while no encoder can take over: a
			// picture that stands comes back, a stopped decoder does not.
			// Nor does one that stops at it get it while no encoder can take over: a short
			// hole is the lesser harm.
			if p.web || first {
				if !rests {
					p.mu.Lock()
					p.progress = time.Now() // the producer works, this is no hang
					p.mu.Unlock()
				}
				return false
			}
		}
	}
	if p.tl != nil {
		var cadence time.Duration
		if copyMode && p.s != nil && !p.tl.started() {
			h, _ := p.s.inputHealth(p.sess.Load())
			cadence = max(relayCopyCadence(h, seg.dur), hlsCopyTarget(h, cut))
		}
		if target, fits := p.tl.fitRelayCut(seg.dur, cadence); !fits && (!copied || seg.dur > relayCopyTargetLimit) {
			if p.log != nil {
				p.log.Warn("owned relay dropped a segment that exceeds the fixed target", "duration", seg.dur, "target", target)
			}
			return false
		}
	}
	p.mu.Lock()
	if !opened {
		p.pieces = [len(p.pieces)]time.Duration{len(p.pieces) - 1: p.gop} // of this producer
		p.pieceNext = 0
	}
	before := slices.Max(p.pieces[:])
	p.pieces[p.pieceNext] = seg.dur
	p.pieceNext = (p.pieceNext + 1) % len(p.pieces)
	if longest := slices.Max(p.pieces[:]); longest != before || !p.tl.started() || p.openingLead {
		p.setHandOverLocked(longest)
	}
	p.openedMedia = true
	p.mu.Unlock()
	p.missed = false
	return true
}

// brokenAfterSegments is how many damaged segments in a row end a copy, once
// they also last that many cuts or the channel has not started. A start that has
// used half its time waits for no other.
const brokenAfterSegments = 3

// copyCutWait is how long a running copy may go without a cut while the input
// sends: longer than the longest cut it takes.
const copyCutWait = relayCopyTargetLimit + time.Second

// producerHangs is how long Ether's own producer may bring nothing while the
// input sends. Copying from the middle of a long GOP takes up to two of them.
const producerHangs = 30 * time.Second

// stillOpening reports a copy, or the encoder that took over from it, whose
// provider sends and which only needs its next keyframe or first picture.
func (p *relayProducer) stillOpening() bool {
	first, _ := p.openingFailure()
	p.mu.Lock()
	copying := (p.dec.VideoCopy || p.escalated) && !p.closed
	p.mu.Unlock()
	h, ok := p.s.inputHealth(p.sess.Load())
	return copying && first == nil && ok && h.sending() && time.Since(p.created) < copyCutWait
}

// copyFits reserves the target for the entire cut before its parts can
// publish. A cut that came out longer than the target still airs as it is.
// Only one beyond relayCopyTargetLimit does not: a jump in the timestamps, which
// no player could follow, or a keyframe that took that long.
func (p *relayProducer) copyFits(parts []*ownedSegment) bool {
	p.mu.Lock()
	copyMode := p.dec.VideoCopy
	convertible := !p.escalated && !p.copyFirst
	cut := p.cut
	p.mu.Unlock()
	if !copyMode {
		return true
	}
	var longest time.Duration
	for _, part := range parts {
		longest = max(longest, part.dur)
	}
	h, _ := p.s.inputHealth(p.sess.Load())
	if target, fits := p.tl.fitRelayCut(longest, max(relayCopyCadence(h, longest), hlsCopyTarget(h, cut))); !fits {
		p.log.Info("owned relay copy cut is longer than the playlist target", "duration", longest, "target", target)
		if p.tl.leavesStill.Load() {
			p.overlong = convertible
			return false
		}
		if longest > relayCopyTargetLimit {
			if convertible {
				p.tooLong = longest
			}
			return false
		}
	}
	return true
}

// openingFailure also checks the active encoder while the run loop is
// blocked waiting for its playlist. The tune deadline can expire during
// FFmpeg's internal recovery delay.
func (p *relayProducer) openingFailure() (error, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	argumentFailure := p.rememberOpeningFailureLocked()
	return p.firstExit, argumentFailure
}

func (p *relayProducer) rememberOpeningFailureLocked() bool {
	if hls, ok := p.hls.(interface{ RelayOpeningFailure() (error, bool) }); ok {
		err, argumentFailure := hls.RelayOpeningFailure()
		if p.firstExit == nil {
			p.firstExit = err
		}
		return argumentFailure
	}
	return false
}

func (p *relayProducer) run(ctx context.Context) {
	warmed := false
	failures := 0
	var flowing time.Time // since when provider data has arrived without a pause
	var stalls int64      // the input's stops when its last segment came
	var backups backupRest
	// A refresh or an owner edit can add a backup after this tune. Check the
	// same inputs as recover, without reading the store every 100 ms while
	// the only input is silent.
	var noBackupUntil time.Time
	hasBackup := func(now time.Time) bool {
		if now.Before(noBackupUntil) {
			return false
		}
		c, cur, _ := p.storedInput(ctx, p.sess.Load())
		if len(p.s.orderedSourceCandidates(c, cur.ID)) != 0 {
			return true
		}
		noBackupUntil = now.Add(3 * time.Second)
		return false
	}
	var renewAfter time.Time
	for sleepCtx(ctx, 100*time.Millisecond) {
		inputSession := p.sess.Load()
		// A retry can be asleep until a source may be asked again. Let it
		// finish that wait and make one final round before closing the channel.
		if p.tl.lastRetryDue() {
			p.recover(ctx, "last check after silence")
			continue
		}
		if now := p.s.clockNow(); p.tl.started() && !now.Before(renewAfter) &&
			p.s.healthGrant(inputSession).needsStreamRenewal(now) {
			p.mu.Lock()
			onSteady := p.steady != nil
			p.mu.Unlock()
			if !onSteady {
				c, src, still := p.storedInput(ctx, inputSession)
				if !still {
					p.recover(ctx, "input removed")
					continue
				}
				err := p.switchSource(ctx, inputSession, c, src, false)
				renewAfter = p.s.clockNow().Add(streamRenewRetry)
				if err == nil {
					failures = 0
					continue
				}
				p.log.Warn("owned relay stream renewal failed", Diagnose("source_resolve", err).LogAttrs()...)
			}
		}
		p.mu.Lock()
		in := p.ingest
		startedAt := p.startedAt
		p.mu.Unlock()
		progress, err := p.step(ctx, in)
		if ctx.Err() != nil {
			return
		}
		tooLong := p.tooLong
		p.tooLong = 0
		if errors.Is(err, transcode.ErrTooManyTranscodes) && !p.tl.started() {
			// Retry admission on this producer within the tune budget.
			// Replacing its grant would discard the buffered input.
			p.openingBusy.Store(true)
			continue
		}
		p.openingBusy.Store(false)
		if err != nil && !p.tl.started() {
			first, argumentFailure := p.openingFailure()
			if argumentFailure && errors.Is(err, errOriginEnded) && !p.tl.hasPending() {
				p.log.Warn("owned relay recovery stopped", "reason", "encoder rejected its arguments", "opening_error", first)
				// The tune can try the next configured input. Re-granting
				// this input would reset FFmpeg's fallback and retry the
				// rejected command.
				p.tl.fail(ownedStartError("source_unavailable", nil, first))
				return
			}
		}
		now := time.Now()
		if progress {
			p.retriedEncoder = false
			failures = 0
			p.mu.Lock()
			p.progress = now
			p.mu.Unlock()
		}
		if !warmed && p.tl.started() {
			warmed = true
			p.tl.warmSlate()
		}
		if err != nil {
			failures++
		}
		if p.takeSteady(ctx) {
			failures = 0
			continue
		}
		p.mu.Lock()
		onSteady := p.steady != nil
		p.mu.Unlock()
		if onSteady {
			// Steady owns recovery now (its ladder and reconnect screen);
			// the deadline and slate still guard this timeline. Only a
			// feed that ended outright brings the relay back.
			if errors.Is(err, errOriginEnded) || failures >= 15 {
				if errors.Is(err, errOriginEnded) {
					p.tl.noteInputFailure()
				}
				p.recover(ctx, "steady feed ended")
			}
			continue
		}
		if runs := p.tl.slateRunCount(); runs > p.slateRuns {
			p.slateRuns = runs
			p.mu.Lock()
			copying := p.dec.VideoCopy
			p.mu.Unlock()
			// The reconnect screen says nothing against the copy.
			if !copying && p.churn(now) {
				p.wantSteady(ctx, "stall")
			}
		}
		ss := p.sess.Load()
		var input *hlsInput
		g := p.s.sessionGrant(ss)
		if g != nil && g.splitPrograms.Load() {
			input = g.hlsIfAny()
		}
		if err == errOriginEnded && input != nil {
			p.dropHedge()
			if input.advanceProgram() {
				failures = 0
				p.restartEncoder(ctx, "program change")
				continue
			}
		}
		programEnding := input != nil && input.programEnding()
		if !programEnding && errors.Is(err, errOriginEnded) {
			p.tl.noteInputFailure()
		}
		h, healthy := p.s.inputHealth(ss)
		if healthy && h.FormatGeneration != 0 {
			switch {
			case p.formatGen == 0:
				p.formatGen = h.FormatGeneration
			case h.FormatGeneration != p.formatGen:
				p.formatGen = h.FormatGeneration
				// Off the loop: this producer keeps ingesting meanwhile.
				go p.startOverlap(ctx)
			}
		}
		if progress && !h.Stalled {
			stalls = h.Stalls
			noBackupUntil = time.Time{}
		}
		p.expireOverlap()
		if healthy && !h.Stalled && !h.Failed && h.DataAge < 2*time.Second {
			if flowing.IsZero() {
				flowing = now
			}
		} else {
			flowing = time.Time{}
		}
		p.mu.Lock()
		last, escalated, copyMode := p.progress, p.escalated, p.dec.VideoCopy
		mediaTimedCopy := p.usesRelayCopyChunks(p.info, p.dec)
		reformat, reopened := p.reformat, p.reopened
		cut, droppedSkewed := p.cut, p.droppedSkewed
		p.mu.Unlock()
		td := p.tl.targetDuration()
		if td <= 0 {
			td = relayTargetFloor(cut)
		}
		started := p.tl.started()
		// A new producer gets ffmpeg's start-up time before the deadline
		// applies to it; afterwards the deadline is one target duration.
		// While the first playlist is still held for startup depth, allow
		// the startup wait budget before treating a slow second segment as
		// keyframe starvation or a stalled producer.
		limit, from, cold := td, last, last.Before(startedAt)
		if cold {
			from, limit = startedAt, 12*time.Second
		} else if !started {
			limit = max(limit, relayStartWait)
		}
		since := now.Sub(from)
		// Keyframe starvation: input has kept arriving for this long
		// without a copy segment being cut. A cold start gets the tune
		// budget, a running stream producerHangs. Measured from when input
		// resumed, so a source returning from a stall first gets to its
		// next keyframe.
		starvedFor := time.Duration(0)
		if !flowing.IsZero() {
			starvedFor = now.Sub(later(from, flowing))
		}
		// Before the first publication no cadence is known: the target
		// stands in for the last segment.
		// A segment is cut at the first keyframe past the target, so a
		// healthy cut can run longer than the last segment (a 1.6 s GOP
		// with a 2 s target alternates 1.6 s and 3.2 s): never size the
		// starvation window below the target.
		lastDur := max(p.tl.lastSegmentDuration(), td)
		skewSlack := time.Duration(droppedSkewed) * max(cut, 2*time.Second)
		starveLimit := producerHangs
		hedgeDelay := max(cut, 2*time.Second) + time.Second + skewSlack
		appleLimit := lastDur + time.Second
		if cold {
			appleLimit = max(relayStartWait, 2*cut+2*time.Second)
		}
		if started {
			// Its viewers have a picture, or had one.
		} else if cold {
			starveLimit = max(relayStartWait, 2*cut+2*time.Second) + skewSlack
			if copyMode && healthy {
				cadence := relayCopyCadence(h, cut)
				// An input may need two keyframes before it has a
				// measurement. Let it finish the first cut before hedging.
				if cadence == 0 {
					cadence = relayStartWait - time.Second
				}
				hedgeDelay = max(hedgeDelay, cadence+time.Second+skewSlack)
				starveLimit = max(starveLimit, hedgeDelay+time.Second)
			}
		} else {
			starveLimit = max(lastDur+time.Second, relayStartWait, relayCopyCadence(h, lastDur)+time.Second)
		}
		starving := !programEnding && copyMode && !cold && started && !escalated && starvedFor > lastDur+500*time.Millisecond
		p.producing.Store(!cold && !flowing.IsZero() && !starving)
		if o := p.trial(); o != nil {
			if programEnding || !copyMode || escalated {
				p.dropTrial()
			} else if p.lookAtTrial(ctx, o) {
				continue
			}
		}
		if h := p.hedgeState(); h != nil {
			switch {
			case programEnding || !cold || escalated:
				p.dropHedge()
			case hedgeCut(ctx, h):
				p.adoptHedge(h)
				continue
			}
		} else if !p.copyFirst && !started && !programEnding && copyMode && cold && !escalated && !flowing.IsZero() && now.Sub(later(startedAt, flowing)) > hedgeDelay {
			p.startHedge(ctx)
		}
		// A copy whose input sends is only waiting for its next keyframe.
		noSegment := limit + 2*td
		if copyMode && healthy && !h.Stalled && !h.silent() {
			noSegment = max(noSegment, copyCutWait)
		}
		ended := errors.Is(err, errOriginEnded) || failures >= 15
		// While no encoder can take over a web page's copy, none is asked for: asking
		// would end its checks.
		noEncoder := p.web && now.Before(p.damageRetryAt)
		escalated = escalated || noEncoder
		var next *pieceStart
		if started && copyMode && !p.copyFirst && !escalated {
			next = p.nextPiece()
		}
		switch {
		case g.copyInputFailingOver():
			p.recover(ctx, "shared input switching to a backup")
		case p.copyFirst && healthy && h.Failed && hasBackup(now):
			g.notifyCopyInputFailover()
			p.recover(ctx, "input failed")
		case reformat != nil && now.Sub(reopened) > 10*time.Second:
			p.reopen(ctx, *reformat)
			if p.churn(now) {
				p.wantSteady(ctx, "format")
			}
		case noEncoder && started && since > producerHangs && hasBackup(now):
			// The page has had nothing for that long, however the input arrives: another
			// input may do better.
			p.recover(ctx, "input damaged")
		case started && p.tl.leavesStill.Load() && copyMode && !p.copyFirst && !escalated && !h.silent() &&
			(p.overlong || starvedFor > appleLimit || next.tooLong(td)):
			// This player does not wait for a late keyframe. The encoder begins
			// with the piece that cannot be listed, so no picture is missing.
			p.overlong, p.encodeFrom = false, next
			p.escalate(ctx, "the player leaves a playlist that stands still")
		case started && copyMode && !p.copyFirst && !escalated && !h.silent() &&
			(next != nil && next.gap > relayCopyTargetLimit || tooLong > 0 && starvedFor >= tooLong-2*time.Second):
			// A continuous run of pictures in the reader proves the gap
			// before the copy has cut it. Without that evidence keep the
			// elapsed-time check to distinguish timestamp jumps.
			p.encodeFrom = next
			p.escalate(ctx, "a gap between keyframes is too long to copy")
		case started && cold && copyMode && !p.copyFirst && !escalated && !h.silent() &&
			(ended && starvedFor > copyCutWait || starvedFor > producerHangs):
			// A copy that was started anew brings nothing either while the
			// input sends: there is no keyframe to cut at.
			p.escalate(ctx, "copy cannot cut segments from this source")
			failures = 0
		case errors.Is(err, errSilentReplacement) && healthy && !h.Stalled && !h.Failed && !h.silent():
			p.retriedEncoder = true
			p.restartEncoder(ctx, err.Error())
			failures = 0
		case ended:
			p.recover(ctx, "relay ended")
			failures = 0
		case programEnding:
			// Give the old producer time to reload the ended playlist
			// and flush its last segment. A stuck drain needs a fresh
			// grant because this one still serves the ended playlist.
			if since > limit+2*td {
				p.recover(ctx, "program drain stalled")
			}
		case healthy && h.Failed && !cold:
			// The tap gave up on this source: fail over now, not after
			// the deadline (a healthy backup should show within ~3 s).
			p.recover(ctx, "input failed")
		case healthy && (h.Stalled || h.Stalls > stalls) && !cold && since > p.tl.lastSegmentDuration() && p.tl.depth() < td && backups.ready(now) && hasBackup(now):
			// The tap's same-source reconnects already run; with a backup
			// at hand the next rung starts now, while the client still
			// plays its buffer, not after the deadline. A reconnect that has
			// just won brings no segment before its next keyframe, and the
			// input may stop again: the backup goes first then, too. While
			// none would open, the input that plays keeps its connection.
			g.notifyCopyInputFailover()
			input := p.inputID()
			p.recover(ctx, "input stalled, backup available")
			backups.asked(time.Now(), p.inputID() != input)
		case !p.copyFirst && copyMode && !escalated && p.damaged.Load() && p.trial() == nil:
			// Re-encode at once (it conceals); Steady takes over when it
			// has capacity, sharing one encode across viewers.
			if !p.convertsInTime() {
				p.log.Info("owned relay stays a copy", "reason", "no card converts a picture this large")
				p.staysCopied()
				break
			}
			// Only this relay's own encoder: it keeps the rate, the size and the
			// sound the player has from the copy.
			p.mu.Lock()
			gaveUp := p.noConverter
			p.mu.Unlock()
			switch {
			case gaveUp:
				p.staysCopied()
			case started && p.stopsAtDamage:
				// The damaged piece was not listed: the encoder begins with it, so
				// no picture is missing and none comes twice.
				p.encodeFrom, p.heldFrom = p.heldFrom, nil
				p.escalate(ctx, "input damage: re-encoding conceals it")
			case !started || !p.overlapDamage(ctx):
				p.escalate(ctx, "input damage: re-encoding conceals it")
			}
		case !p.copyFirst && copyMode && !escalated && !started && !mediaTimedCopy && starvedFor > starveLimit && !h.silent():
			// Copy cannot cut where the source has no keyframe (lost, or a
			// GOP far longer than the target). Re-encode, which cuts on its
			// own keyframes.
			p.wantSteady(ctx, "keyframe")
			p.escalate(ctx, "copy cannot cut segments from this source")
		case started && starvedFor > starveLimit && !h.silent():
			// The input sends and Ether's own producer brings nothing more:
			// it hangs. Start it anew on the same input, copied as before.
			if cold {
				p.recover(ctx, "relay ended")
			} else {
				p.restartEncoder(ctx, "no segment while the input sends")
			}
		case since > limit:
			switch {
			case healthy && h.Failed:
				p.recover(ctx, "input failed")
			case p.tl.depth() >= td:
				// The reserve still covers the client; ffmpeg's own input
				// retries (and the tap's reconnects) get that long.
			case healthy && h.Kind == "ts" && !h.Failed:
				// The tap is reconnecting the same source underneath this
				// ffmpeg and splices it back in (no EOF, continuous
				// timestamps). Re-granting would close the tap mid-reconnect
				// and throw its reserve away; slate covers the gap, and only
				// InputFailed (or a backup above) moves on.
			case since > noSegment:
				// The tap reconnects the same source while slate covers;
				// fall through when that takes too long.
				p.recover(ctx, "no segment")
			}
		}
	}
}

// reencodeDecision is the current source converted: video re-encoded (cut
// on its own keyframes), in the producer's container.
func (p *relayProducer) reencodeDecision() (core.Decision, bool) {
	p.mu.Lock()
	info, dec := p.info, p.dec
	p.mu.Unlock()
	caps, opts := p.caps, liveAudioOptions(info, p.caps)
	next := p.s.transcoder().Decide(info, caps, opts)
	if next.VideoCopy {
		return next, false
	}
	if caps.Protocol == "vela" && next.VideoCodec == "hevc" && transcode.OutputDynamicRange(info, next) == "sdr" &&
		caps.SupportsVideo("h264") && (len(caps.TranscodeVideoCodecs) == 0 || slices.Contains(caps.TranscodeVideoCodecs, "h264")) {
		// The encoder has a troubled stream to decode as well. H.264 spares a processor
		// that has to do both from making HEVC at live speed.
		caps.TranscodeVideoCodecs = []string{"h264"}
		if other := p.s.transcoder().Decide(info, caps, opts); other.EncodesVideo(info) && other.VideoCodec == "h264" {
			next = other
		}
	}
	next.Container = dec.Container
	return p.keepAudio(info, next), true
}

type relayHedge struct {
	relayLaunch
	dec  core.Decision
	info core.MediaInfo
	at   time.Time
}

func (h *relayHedge) close() {
	if h != nil {
		h.cancel()
		h.hls.Close()
	}
}

// startHedge starts a re-encode beside a copy producer that has not cut
// its first segment: a source GOP longer than the tune budget would
// otherwise hold the first picture back until its second keyframe.
func (p *relayProducer) startHedge(ctx context.Context) {
	next, ok := p.reencodeDecision()
	if !ok {
		return
	}
	p.mu.Lock()
	info := p.info
	p.mu.Unlock()
	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	launch, err := p.launch(sctx, info, next, p.s.latencyPolicy().SegmentDuration(), false)
	if err != nil {
		p.log.Warn("owned relay could not hedge a slow copy start", Diagnose("relay_hedge", err).LogAttrs()...)
		return
	}
	p.mu.Lock()
	if p.closed || p.hedge != nil {
		p.mu.Unlock()
		launch.cancel()
		launch.hls.Close()
		return
	}
	p.hedge = &relayHedge{relayLaunch: launch, dec: next}
	p.mu.Unlock()
	p.log.Info("owned relay hedging a slow copy start with a re-encode", "producer", launch.id)
}

func (p *relayProducer) hedgeState() *relayHedge {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hedge
}

func (p *relayProducer) dropHedge() {
	p.mu.Lock()
	h := p.hedge
	p.hedge = nil
	p.mu.Unlock()
	h.close()
}

// adoptHedge makes a hedge that cut first the producer.
func (p *relayProducer) adoptHedge(h *relayHedge) {
	p.mu.Lock()
	if p.hedge != h {
		p.mu.Unlock()
		return
	}
	p.hedge = nil
	p.escalated = true
	info := p.info
	p.mu.Unlock()
	p.log.Warn("owned relay switching producer to re-encode", "reason", "the re-encode cut first")
	if err := p.adoptLaunch(h.relayLaunch, info, h.dec, p.s.latencyPolicy().SegmentDuration(), true); err != nil {
		h.close()
	}
}

func hedgeCut(ctx context.Context, h *relayHedge) bool {
	body, _, err := (&localRelayOrigin{hls: h.hls}).media(ctx)
	if err != nil {
		return false
	}
	m, ok := parseMediaPlaylist(body, nil)
	return ok && len(m.segments) > 0
}

// reopen restarts the producer on the same input, from its new format,
// after the source changed codecs, deciding again for the new audio.
func (p *relayProducer) reopen(ctx context.Context, f mediaFormat) {
	p.mu.Lock()
	p.reopened = time.Now()
	cut := p.cut
	overlap := p.overlap
	p.overlap = nil
	p.mu.Unlock()
	info, dec := p.reopenPlan(f)
	if overlap == nil {
		// No program change at the tap: a codec switch only this relay
		// saw, which the source's history must still count.
		ss := p.sess.Load()
		ss.mu.Lock()
		c, src := ss.info.Channel, ss.inputSource
		ss.mu.Unlock()
		p.s.noteSourceEvidence(c.ID, src, SourceEvidence{FormatChanges: 1})
	}
	match := overlap != nil && overlap.dec.VideoCopy == dec.VideoCopy && overlap.dec.AudioCopy == dec.AudioCopy && (dec.AudioCopy || overlap.dec.AudioCodec == dec.AudioCodec)
	p.log.Warn("owned relay reopening for the source's new format", "format", f.String(), "audio_copy", dec.AudioCopy, "audio_codec", dec.AudioCodec, "overlapped", match)
	if overlap != nil {
		if match {
			// Started when the program changed: its first segment is
			// already cut, ready at the splice.
			if err := p.adoptLaunch(overlap.relayLaunch, info, overlap.dec, cut, true); err != nil {
				overlap.close()
			}
			return
		}
		overlap.close()
	}
	sctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := p.start(sctx, info, dec, cut, true, true); err != nil {
		p.log.Warn("owned relay reopen failed", Diagnose("relay_reopen", err).LogAttrs()...)
		p.recover(ctx, "reopen failed")
	}
}

// reopenPlan is the producer's input and decision for the source's new
// format.
func (p *relayProducer) reopenPlan(f mediaFormat) (core.MediaInfo, core.Decision) {
	p.mu.Lock()
	info, prev := p.info, p.dec
	prevAudio := prev.AudioCodec
	if prev.AudioCopy {
		prevAudio = ""
		for _, a := range info.Streams {
			if a.Type == "audio" {
				prevAudio = a.Codec
				break
			}
		}
	}
	p.mu.Unlock()
	info.Streams = append([]core.StreamInfo(nil), info.Streams...)
	// A converted segment describes the encoder, not the provider.
	if v := info.Video(); v != nil && (f.fromInput || prev.VideoCopy) && f.width > 0 &&
		(f.scanKnown || f.video == "h264") && v.HEVCFieldSequence != f.fields {
		v.Codec, v.CodecString, v.Profile, v.Level = f.video, "", "", 0
		v.Width, v.Height, v.CodedWidth, v.CodedHeight = f.width, f.height, f.width, f.height
		v.HEVCFieldSequence, v.Interlaced = f.fields, f.interlaced
		v.FieldOrder, v.ProbedInterlaced, v.DisplayAspectRatio = "", nil, ""
		if f.fields {
			v.Height *= 2
		}
	}
	if len(f.audio) > 0 {
		for i := range info.Streams {
			if info.Streams[i].Type == "audio" {
				a := f.audio[0]
				info.Streams[i].Codec, info.Streams[i].CodecString, info.Streams[i].Profile = a.codec, "", ""
				info.Streams[i].Channels, info.Streams[i].SampleRate, info.Streams[i].ChannelLayout = a.channels, a.rate, ""
				break
			}
		}
	}
	dec, _, _ := p.s.relayPlan(p.sess.Load(), info)
	stereo := len(f.audio) > 0 && f.audio[0].channels > 0 && f.audio[0].channels <= 2
	surround := p.caps.SupportsAudio("ac3") || p.caps.SupportsAudio("eac3")
	if !prev.VideoCopy && prevAudio == "aac" && dec.AudioCopy && len(f.audio) > 0 && f.audio[0].codec != "aac" && (stereo || !surround) {
		// A converting relay already re-encodes its picture: keep its
		// sound AAC too, so the client meets a discontinuity but no
		// codec change (an Apple player's AAC->AC-3 renderer switch alone
		// freezes about a second). Only when AAC keeps every channel:
		// transcode's AAC is stereo, so a surround source the client can
		// play stays surround through the ordinary decision.
		caps := p.caps
		caps.AudioCodecs = []string{"aac"}
		next := p.s.transcoder().Decide(info, caps, liveAudioOptions(info, caps))
		if !next.AudioCopy && !next.VideoCopy {
			next.Container = prev.Container
			dec = next
		}
	}
	return info, p.keepAudio(info, dec)
}

// Plex on tvOS can follow changes in picture size and frame rate, but
// freezes on H.264 to HEVC even with the same sound. Prefer the codec
// already on air while the backup is playing. A matching line copies again.
func (p *relayProducer) keepPicture(info core.MediaInfo, d core.Decision) core.Decision {
	caps := p.caps
	if !d.VideoCopy || d.Container != transcode.ContainerMPEGTS || !plexOnAppleTV(caps) ||
		caps.NoVideoTranscode || !p.s.o.OperatorPolicy.Allows(operatorpolicy.VideoEncode) {
		return d
	}
	p.tl.mu.Lock()
	want, container := p.tl.format.video, p.tl.hint.container
	p.tl.mu.Unlock()
	v := info.Video()
	if container != "ts" || v == nil || v.Codec == want || (want != "h264" && want != "hevc") ||
		(len(caps.TranscodeVideoCodecs) != 0 && !slices.Contains(caps.TranscodeVideoCodecs, want)) ||
		!p.s.convertsInTime(v) {
		return d
	}
	p.mu.Lock()
	sdr := want == "h264" || transcode.OutputDynamicRange(p.info, p.dec) == "sdr"
	p.mu.Unlock()
	if sdr {
		caps.HDR10, caps.DolbyVision = false, false
	}
	caps.VideoCodecs, caps.TranscodeVideoCodecs = []string{want}, []string{want}
	next := p.s.transcoder().Decide(info, caps, liveAudioOptions(info, caps))
	if !next.EncodesVideo(info) || next.VideoCodec != want {
		return d
	}
	next.Container = d.Container
	return p.keepAudio(info, next)
}

// Plex on tvOS keeps fetching after an AC-3 to AAC switch but stops
// playing. AC-3 surround to stereo plays, so stereo needs no upmix.
// Use the last published programme, even while a card is on air.
func (p *relayProducer) runningAudio() audioFormat {
	if !plexOnAppleTV(p.caps) {
		return audioFormat{}
	}
	p.tl.mu.Lock()
	defer p.tl.mu.Unlock()
	if p.tl.hint.container == "ts" && len(p.tl.format.audio) == 1 {
		a := p.tl.format.audio[0]
		if (a.codec == "aac" || a.codec == "ac3" || a.codec == "eac3") && a.rate > 0 && a.channels > 0 && a.channels <= 6 {
			return a
		}
	}
	return audioFormat{}
}

// steadyChangesSound reports that a Steady hand-off would change the sound a player has
// within the programme it plays, and that this player does not get over that. Steady
// makes AAC in stereo.
func steadyChangesSound(caps core.ClientCaps, tl *ownedTimeline) bool {
	if !plexOnAppleTV(caps) {
		return false
	}
	tl.mu.Lock()
	defer tl.mu.Unlock()
	if len(tl.window) == 0 || len(tl.format.audio) == 0 {
		return false // it has no sound yet
	}
	a := tl.format.audio[0]
	return a.codec != "" && (a.codec != "aac" || a.channels > 0 && a.channels != 2)
}

func (a audioFormat) codecChanged(codec string) bool {
	return a.codec != "" && codec != "" && a.codec != codec
}

func (p *relayProducer) keepAudio(info core.MediaInfo, d core.Decision) core.Decision {
	want := p.runningAudio()
	if want.codec == "" || d.Container != transcode.ContainerMPEGTS || d.AudioSampleRate < 0 {
		return d
	}
	for _, a := range info.Streams {
		if a.Type != "audio" || a.Index != d.AudioStream {
			continue
		}
		codec := d.AudioCodec
		if d.AudioCopy {
			codec = a.Codec
		}
		if want.codecChanged(codec) {
			d.AudioCopy, d.AudioCodec = false, want.codec
			d.AudioChannels, d.AudioSampleRate = min(want.channels, a.Channels), want.rate
		}
		break
	}
	return d
}

// startOverlap starts a producer on the input's new program as soon as the
// tap sees it change. It probes the new program first and decides as a
// reopen would (a stereo source on a converting relay keeps AAC; copy and
// a surround source the client plays keep the source audio), so when the old
// producer's first mislabeled segment arrives, the replacement's first
// segment is already cut.
func (p *relayProducer) startOverlap(ctx context.Context) {
	p.mu.Lock()
	cut, gen, busy, began := p.cut, p.gen, p.overlap != nil || p.closed, time.Now()
	p.mu.Unlock()
	if busy {
		return
	}
	var f mediaFormat
	if input, err := p.s.relayInputFormat(p.sess.Load()); err == nil {
		f = sniffInputFormat(ctx, input)
		f.fromInput = true
	}
	info, dec := p.reopenPlan(f)
	p.launchMu.Lock()
	defer p.launchMu.Unlock()
	p.mu.Lock()
	stale := p.closed || p.hls == nil || p.overlap != nil || p.gen != gen || p.reopened.After(began)
	// A change of field layout needs a new graph even when the audio PMT
	// still matches. Let the run loop reopen from this same format read.
	if !stale && info.Video() != nil && p.info.Video() != nil && info.Video().HEVCFieldSequence != p.info.Video().HEVCFieldSequence {
		p.reformat = &f
		p.mu.Unlock()
		return
	}
	p.mu.Unlock()
	if stale {
		return
	}
	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	launch, err := p.launch(sctx, info, dec, cut, true)
	if err != nil {
		p.log.Warn("owned relay could not overlap a program change", Diagnose("relay_overlap", err).LogAttrs()...)
		return
	}
	p.mu.Lock()
	if p.closed || p.overlap != nil || p.reopened.After(began) {
		// Closed, raced, or the reopen already happened without it.
		p.mu.Unlock()
		launch.cancel()
		launch.hls.Close()
		return
	}
	p.overlap = &relayHedge{relayLaunch: launch, dec: dec, info: info, at: time.Now()}
	p.mu.Unlock()
	p.log.Info("owned relay started a producer on the input's new program", "producer", launch.id, "format", f.String(), "audio_copy", dec.AudioCopy, "audio_codec", dec.AudioCodec)
}

// sniffInputFormat reads the start of the input's newest program (the tap
// holds it from its first keyframe, so it arrives at once) and describes its
// streams; an unknown format when that takes longer than a second.
func sniffInputFormat(ctx context.Context, input string) mediaFormat {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, input, nil)
	if err != nil {
		return mediaFormat{}
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return mediaFormat{}
	}
	defer res.Body.Close()
	buf := make([]byte, 0, 512<<10)
	chunk := make([]byte, 64<<10)
	for len(buf) < cap(buf) {
		n, err := res.Body.Read(chunk)
		buf = append(buf, chunk[:n]...)
		if f := inspectTS(buf[:len(buf)/tsPacket*tsPacket]); f.known && len(f.audio) > 0 && f.audio[0].channels > 0 && (f.video != "hevc" || f.scanKnown) {
			return f
		}
		if err != nil {
			break
		}
	}
	return inspectTS(buf[:len(buf)/tsPacket*tsPacket])
}

// expireOverlap retires an overlap that no codec change followed (a program
// change the old producer copes with, such as new PIDs).
func (p *relayProducer) expireOverlap() {
	p.mu.Lock()
	o := p.overlap
	if o == nil || time.Since(o.at) < 10*time.Second || p.reformat != nil {
		p.mu.Unlock()
		return
	}
	p.overlap = nil
	p.mu.Unlock()
	o.close()
}

// staysCopied lets a damaged copy play on with its faults, because no encoder can take
// over. Two minutes later it may ask again. Whatever else ends a copy still does.
func (p *relayProducer) staysCopied() {
	p.mu.Lock()
	p.escalated = false
	p.damageRetryAt = time.Now().Add(steadyRetry)
	p.mu.Unlock()
	p.badSegments, p.badMedia = 0, 0
	p.damaged.Store(false)
}

// convertsInTime is false for a picture above HD on a server without a card: its
// processor would fall behind, and that is worse than some damage.
func (p *relayProducer) convertsInTime() bool {
	p.mu.Lock()
	v := p.info.Video()
	p.mu.Unlock()
	return p.s.convertsInTime(v)
}

func (s *Service) convertsInTime(v *core.StreamInfo) bool {
	if v == nil || v.Width <= 1920 && v.Height <= 1088 {
		return true
	}
	hw := s.transcoder().HWAccel()
	return hw.Name != "" && hw.Name != transcode.AccelNone
}

// tornSince reports that packets of the picture went missing in the input since the piece
// before.
func (p *relayProducer) tornSince() bool {
	if p.s == nil {
		return false
	}
	h, _ := p.s.inputHealth(p.sess.Load())
	before := p.torn
	p.torn = h.torn
	return h.torn > before
}

// damageCheckable limits the per-segment decode check to pictures it can
// decode well inside a segment's time on one thread.
func damageCheckable(f mediaFormat) bool {
	switch f.video {
	case "h264", "mpeg2video":
		return f.width <= 1920 && f.height <= 1088
	case "hevc":
		return f.width > 0 && f.width <= 1920 && f.height <= 1088
	}
	return false
}

// judged is what a copied piece is judged by. One that begins with a picture's description
// stands for itself. Others begin at a picture the provider marks as a place to begin, or
// anywhere: alone nothing in them can be decoded, however sound they are. The last
// description is put in front of them. Where there is none, only what follows the first one
// in them is judged, and without one nothing is.
func (p *relayProducer) judged(seg *ownedSegment) [][]byte {
	pictures := readTSPictures(seg.data, seg.format.video)
	last := p.description
	if pictures.description != nil {
		p.description = pictures.description
	}
	switch {
	case pictures.opens:
		return [][]byte{seg.data}
	case last != nil:
		return [][]byte{pictures.describe(last), seg.data}
	case pictures.first >= 0:
		return [][]byte{pictures.tables, seg.data[pictures.first:]}
	}
	return nil
}

// damageCheckWait is how long a piece may be decoded for damage before it counts as
// sound. A web page's player stops at what is missed, so a long piece gets its time.
func damageCheckWait(web bool, piece time.Duration) time.Duration {
	if web {
		return min(max(700*time.Millisecond, piece/3), 4*time.Second) // a time stamp can jump
	}
	return 700 * time.Millisecond
}

// segmentDamaged decodes one piece (one thread, errors only, bounded) and
// reports decoder or transport damage: corrupt or missing packets that a copy
// relay would otherwise pass to the player. Known benign demuxer/muxer
// diagnostics (such as repeated CMAF MOOV atoms) are ignored so healthy copy
// relays are not unnecessarily escalated to re-encode. A check that cannot
// finish in time reports no damage.
func (s *Service) segmentDamaged(wait time.Duration, parts ...[]byte) (bool, string) {
	ffmpeg := s.ffmpegPath()
	if ffmpeg == "" {
		return false, ""
	}
	ctx, cancel := context.WithTimeout(s.serviceContext(), wait)
	defer cancel()
	return decodedDamage(ctx, ffmpeg, parts...)
}

func decodedDamage(ctx context.Context, ffmpeg string, parts ...[]byte) (bool, string) {
	readers := make([]io.Reader, len(parts))
	for i, part := range parts {
		readers[i] = bytes.NewReader(part)
	}
	// Nobody looks at these pictures: smoothing them would take a fifth of the time.
	cmd := encguard.Guard(exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-v", "error", "-threads", "1", "-skip_loop_filter", "all", "-f", "mpegts", "-i", "pipe:0", "-f", "null", "-"))
	cmd.Stdin = io.MultiReader(readers...)
	var scan segmentDamageScanner
	cmd.Stderr = &scan
	if err := cmd.Run(); err != nil && ctx.Err() != nil {
		return false, ""
	}
	damaged, _ := scan.result()
	return damaged, scan.kinds()
}

const segmentDamageSampleLimit = 200

type segmentDamageScanner struct {
	partial     []byte
	damageLines int
	prevIgnored bool
	firstSample string
	lines       map[string]int // of each kind, without addresses and numbers
	lastKind    string
}

func (s *segmentDamageScanner) Write(p []byte) (int, error) {
	rest := p
	for len(rest) > 0 {
		if i := bytes.IndexByte(rest, '\n'); i >= 0 {
			line := string(append(s.partial, rest[:i]...))
			s.partial = s.partial[:0]
			s.consumeLine(line)
			rest = rest[i+1:]
			continue
		}
		if len(s.partial) < 4<<10 {
			need := min(len(rest), (4<<10)-len(s.partial))
			s.partial = append(s.partial, rest[:need]...)
		}
		break
	}
	return len(p), nil
}

func (s *segmentDamageScanner) consumeLine(raw string) {
	line := strings.TrimSpace(raw)
	if line == "" {
		return
	}
	lower := strings.ToLower(line)
	if strings.HasPrefix(lower, "last message repeated ") {
		if s.prevIgnored || s.damageLines == 0 {
			return
		}
		n := 1
		_, _ = fmt.Sscanf(lower, "last message repeated %d", &n)
		s.count(s.lastKind, max(1, n))
		return
	}
	if isBenignSegmentStderrLine(lower) {
		s.prevIgnored = true
		return
	}
	s.prevIgnored = false
	s.count(damageKind(line), 1)
	if s.firstSample == "" {
		if len(line) > segmentDamageSampleLimit {
			line = textclip.Bytes(line, segmentDamageSampleLimit)
		}
		s.firstSample = line
	}
}

func (s *segmentDamageScanner) result() (bool, string) {
	if len(s.partial) > 0 {
		line := string(s.partial)
		s.partial = s.partial[:0]
		s.consumeLine(line)
	}
	return s.damageLines >= 2, s.firstSample
}

func (s *segmentDamageScanner) count(kind string, n int) {
	s.lastKind = kind
	s.damageLines += n
	if s.lines == nil {
		s.lines = map[string]int{}
	}
	if _, known := s.lines[kind]; !known && len(s.lines) >= 32 {
		kind = "other"
	}
	s.lines[kind] += n
}

// kinds says how many lines of each kind there were, the most frequent first. The first
// line alone says little: a harmless one often stands before those that count.
func (s *segmentDamageScanner) kinds() string {
	kinds := slices.Collect(maps.Keys(s.lines))
	slices.SortFunc(kinds, func(a, b string) int { return cmp.Or(s.lines[b]-s.lines[a], strings.Compare(a, b)) })
	out := make([]string, 0, 5)
	for _, kind := range kinds[:min(5, len(kinds))] {
		out = append(out, fmt.Sprintf("%dx %s", s.lines[kind], kind))
	}
	return strings.Join(out, "; ")
}

// damageKind is a line without its component's address and with every number as #.
func damageKind(line string) string {
	if strings.HasPrefix(line, "[") {
		if _, rest, ok := strings.Cut(line, "] "); ok {
			line = rest
		}
	}
	var b strings.Builder
	digits := false
	for _, c := range textclip.Bytes(line, segmentDamageSampleLimit) {
		if c >= '0' && c <= '9' {
			if !digits {
				b.WriteByte('#')
			}
			digits = true
			continue
		}
		digits = false
		b.WriteRune(c)
	}
	return b.String()
}

func classifySegmentDamageStderr(stderr string) (bool, string) {
	var scan segmentDamageScanner
	_, _ = scan.Write([]byte(stderr))
	return scan.result()
}

// isBenignSegmentStderrLine matches ffmpeg error-level diagnostics that appear
// on healthy live inputs rather than corrupt or dropped media packets.
func isBenignSegmentStderrLine(lower string) bool {
	switch {
	case strings.Contains(lower, "found duplicated moov atom"):
		// Repeated CMAF/fMP4 init boxes occur at normal live boundaries and
		// ffmpeg skips them cleanly without damaging decoded video.
		return true
	case strings.HasPrefix(lower, "libva info:"):
		return true
	case strings.Contains(lower, "timestamp discontinuity"):
		return true
	case strings.Contains(lower, "non-existing sps") && strings.Contains(lower, "referenced in buffering period"):
		// A side message stands before the picture's description. A description that is
		// really missing makes ffmpeg complain about the pictures as well.
		return true
	case strings.Contains(lower, "mmco: unref short failure"), strings.Contains(lower, "number of reference frames") && strings.Contains(lower, "exceeds max"):
		// A picture that is to be let go is not there, so one too many is kept. Sound
		// pieces that begin within a group bring these. A torn picture brings other lines
		// as well; one that is missing whole may bring none.
		return true
	case strings.HasPrefix(lower, "[null @") && strings.Contains(lower, "non monotonically increasing dts"):
		return true
	default:
		return false
	}
}

// refusedInputPause is how long inputs that did not open are left alone.
const refusedInputPause = 15 * time.Second

// backupRest lets an input that only stumbles ask backups that did not open once
// in 15 seconds at most. An input that failed for good does not ask it.
type backupRest struct{ until time.Time }

func (b *backupRest) ready(now time.Time) bool { return !now.Before(b.until) }

func (b *backupRest) asked(now time.Time, switched bool) {
	b.until = time.Time{}
	if !switched {
		b.until = now.Add(refusedInputPause)
	}
}

func (p *relayProducer) inputID() string {
	ss := p.sess.Load()
	ss.mu.Lock()
	defer ss.mu.Unlock()
	return ss.inputSource.ID
}

// escalate replaces a copy producer with a re-encode of the same input.
func (p *relayProducer) escalate(ctx context.Context, why string) {
	p.mu.Lock()
	if p.escalated {
		p.mu.Unlock()
		return
	}
	p.escalated = true
	info := p.info
	p.mu.Unlock()
	p.dropHedge()
	p.dropTrial()
	next, ok := p.reencodeDecision()
	if !ok {
		if p.web || p.stopsAtDamage {
			p.staysCopied() // and goes on being looked at, for the player's sake
		}
		return
	}
	p.log.Warn("owned relay switching producer to re-encode", "reason", why)
	p.tl.producerChanging()
	sctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cut := min(p.tl.targetDuration(), p.s.latencyPolicy().SegmentDuration())
	if cut <= 0 {
		cut = p.s.latencyPolicy().SegmentDuration()
	}
	p.encodeFrom.join()
	if err := p.start(sctx, info, next, cut, false, false); err != nil {
		p.encodeFrom.leave()
		p.log.Warn("owned relay re-encode producer failed", Diagnose("relay_escalate", err).LogAttrs()...)
		if p.damaged.Load() && p.copying() && ctx.Err() == nil {
			p.staysCopied()
			return
		}
		p.recover(ctx, "re-encode start failed")
	}
}

func (p *relayProducer) restartEncoder(ctx context.Context, why string) {
	p.mu.Lock()
	info, dec, cut := p.info, p.dec, p.cut
	p.mu.Unlock()
	p.log.Info("owned relay restarting live encoder", "reason", why)
	p.tl.producerChanging()
	sctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := p.start(sctx, info, dec, cut, false, false); err != nil && ctx.Err() == nil {
		p.log.Warn("owned relay encoder restart failed", Diagnose("relay_program_restart", err).LogAttrs()...)
		p.recover(ctx, "encoder restart failed")
	}
}

// storedInput is the session's channel and its input as they are stored now, and
// whether the channel still has that input.
func (p *relayProducer) storedInput(ctx context.Context, ss *session) (Channel, StreamSource, bool) {
	ss.mu.Lock()
	c, cur, ephemeral := ss.info.Channel, ss.inputSource, ss.ephemeral
	ss.mu.Unlock()
	if !ephemeral {
		c = p.s.withStoredInputs(ctx, c)
	}
	for _, src := range c.StreamSources {
		if src.ID == cur.ID {
			return c, src, src.Enabled
		}
	}
	return c, cur, len(c.StreamSources) == 0
}

// recover restarts the relay on the next source in the channel's health
// order, or on the same one when it is the only source.
func (p *relayProducer) recover(ctx context.Context, why string) {
	// An encoder beside a copy reads the input that is being left.
	p.dropTrial()
	ss := p.sess.Load()
	// The active input holds its resolved URL. Start from the stored
	// source: it can have a new address, or a stream opener issues a fresh one.
	c, cur, still := p.storedInput(ctx, ss)
	candidates := append(p.s.orderedSourceCandidates(c, cur.ID), cur)
	if !still && len(candidates) > 1 {
		candidates = candidates[:len(candidates)-1]
	} else if why == "relay ended" || p.s.healthGrant(ss).needsStreamRenewal(p.s.clockNow()) {
		// The local muxer can end while the provider is still available.
		// Reopen the selected feed before probing unrelated backups.
		candidates = append([]StreamSource{cur}, candidates[:len(candidates)-1]...)
	}
	closed := p.s.closedInputs(c)
	candidates = slices.DeleteFunc(candidates, func(src StreamSource) bool { return slices.Contains(closed, src.ID) })
	// Only a provider outage needs a last look. A muxer that never
	// produces a picture despite continuous input keeps the original end.
	if p.tl != nil {
		if h, ok := p.s.inputHealth(ss); !ok || liveInputOutage(h, p.tl.targetDuration()) {
			p.tl.mu.Lock()
			p.tl.lastRetry = p.tl.now()
			p.tl.mu.Unlock()
		}
	}
	p.log.Warn("owned relay recovering", "reason", why, "input", cur.ID, "candidates", len(candidates))
	inputFailed := false
	switch why {
	case "input failed", "input stalled, backup available", "shared input switching to a backup", "last check after silence":
		// The recovery already observed an input failure, even if the tap
		// has since reconnected or the source never had a health snapshot.
		inputFailed = true
	default:
		// Reopening or switching can revoke the current grant. Read its
		// condition before starting either operation.
		if h, ok := p.s.inputHealth(ss); ok {
			target := p.s.latencyPolicy().SegmentDuration()
			if p.tl != nil {
				target = max(target, p.tl.targetDuration())
			}
			inputFailed = h.silent() || h.Stalled || liveInputOutage(h, target)
		} else {
			inputFailed = why == "no segment"
		}
	}
	// Even a failed backup can revoke the departing grant. Forget its
	// codecs now so a fresh tune can inspect a changed program at the same URL.
	if g := p.s.sessionGrant(ss); g != nil {
		key := grantProbeKey(ss, g)
		p.s.probeMu.Lock()
		delete(p.s.probeCache, key)
		p.s.probeMu.Unlock()
	}
	var due time.Time // when an input may be opened again
	for _, src := range candidates {
		if ctx.Err() != nil {
			return
		}
		err := p.switchSource(ctx, ss, c, src, src.ID != cur.ID)
		if refusedInText(err) && src.ID != cur.ID {
			// The place of the input that was just left is not free at once.
			err = p.switchSource(ctx, ss, c, src, true)
		}
		if err != nil {
			var tune *TuneError
			if errors.As(err, &tune) && tune.early {
				// It was not asked, which says nothing against it.
				if at := time.Now().Add(tune.RetryAfter); due.IsZero() || at.Before(due) {
					due = at
				}
			} else if !errors.Is(err, context.Canceled) {
				p.s.recordSourceHealth(c.ID, src, err, false)
			}
			p.log.Warn("owned relay source unavailable", append(Diagnose("relay_failover", err).LogAttrs(), "input", src.ID)...)
			continue
		}
		if src.ID != cur.ID {
			if inputFailed {
				p.s.recordSourceHealth(c.ID, cur, errOriginStalled, false)
			}
			p.s.emitSourceFailover(c, cur.ID, src.ID, why, "relay")
			p.log.Warn("owned relay switched source", append([]any{"from", cur.ID, "to", src.ID}, p.s.duplicateFailoverLogAttrs(c, cur, src)...)...)
		}
		return
	}
	// A refused early attempt has not reached the provider. Honour the
	// door's next opening before calling a round the last one.
	if p.tl != nil {
		p.tl.mu.Lock()
		if p.tl.stopRecovery != nil && !p.tl.recoverySince.IsZero() && !p.tl.lastRetry.Before(p.tl.recoverySince.Add(silentChannelEnd)) {
			if due.IsZero() {
				p.tl.endSilentLocked()
				p.tl.mu.Unlock()
				return
			}
			p.tl.lastRetry = p.tl.recoverySince
		}
		p.tl.mu.Unlock()
	}
	// Nothing opened: slate continues; the next deadline tries again.
	p.mu.Lock()
	p.startedAt = time.Now()
	p.mu.Unlock()
	sleepCtx(ctx, max(time.Second, time.Until(due)))
}

func (s *Service) resolveSessionSource(ctx context.Context, ss *session, c Channel, src *StreamSource) (raw string, rawHdrs map[string]string, hdrs http.Header, err error) {
	ss.mu.Lock()
	direct := ss.direct
	ss.mu.Unlock()
	if direct != nil {
		dURL, dRawHdrs, dHdrs, _, dGen, dInvalid, _ := direct.current()
		if dInvalid || !validHTTP(dURL) {
			dURL, dRawHdrs, dHdrs, _, err = direct.refresh(ctx, dGen)
			if err != nil {
				return "", nil, nil, err
			}
		}
		return dURL, dRawHdrs, dHdrs, nil
	}
	raw, hdrs, err = s.resolveStreamSource(ctx, c, src)
	return raw, src.Headers, hdrs, err
}

func (p *relayProducer) switchSource(ctx context.Context, ss *session, c Channel, src StreamSource, probe bool) error {
	sctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	raw, rawHdrs, headers, err := p.s.resolveSessionSource(sctx, ss, c, &src)
	if err != nil {
		return err
	}
	grantSrc := src
	grantSrc.URL = raw
	grantSrc.Headers = rawHdrs
	renew := src.streamOpenURL != "" && !probe
	previous := p.s.sessionGrant(ss)
	if renew {
		if previous != nil && previous.ownedRelay.Load() {
			if h := previous.hlsIfAny(); h != nil {
				if h.renewalPositions().video.valid {
					err := p.overlapRenewal(sctx, ss, grantSrc, headers, h)
					if !errors.Is(err, ErrProviderBusy) && !errors.Is(err, errRenewalChangedInputFormat) {
						return err
					}
				}
				p.renewalPositions = p.drainForRenewal(sctx, h)
			}
		}
	}
	// End the old readers before revoking their URL. Otherwise the old
	// muxer can keep restarting against a grant we just removed.
	p.launchMu.Lock()
	p.retireForReplacement()
	p.launchMu.Unlock()
	p.s.revokeInput(ss)
	if previous.copyInputFailingOver() && previous.source != "" && previous.source == providerSourceID(c, src) {
		// Give the other renditions a chance to drop the failed grant so
		// switching feeds on a one-slot account can acquire the same slot.
		wait := time.NewTimer(time.Second)
		defer wait.Stop()
		select {
		case <-previous.copyInput.retired:
		case <-wait.C:
		case <-sctx.Done():
			return sctx.Err()
		}
	}
	ss.setSniffedManifest(nil)
	if err := p.s.grantInputForContext(sctx, ss, grantSrc, headers, true, p.s.latencyPolicy().TargetLatency()); err != nil {
		return err
	}
	started := false
	ss.mu.Lock()
	oldURL, oldSource, oldHeaders := ss.inputURL, ss.inputSource, ss.inputHeaders
	ss.inputURL, ss.inputSource, ss.inputHeaders = raw, grantSrc, headers.Clone()
	ss.mu.Unlock()
	defer func() {
		if !started {
			p.s.revokeInput(ss)
			ss.mu.Lock()
			ss.inputURL, ss.inputSource, ss.inputHeaders = oldURL, oldSource, oldHeaders
			ss.mu.Unlock()
		}
	}()
	if _, err := p.s.paceSessionInput(sctx, ss); err != nil {
		return err
	}
	// Open through the grant before starting another muxer. A fresh grant
	// re-reads the manifest or opens a new TS tap and reports real upstream
	// failures even if the codec probe can be served from cache.
	if _, _, err := p.s.sniffInput(sctx, ss, 7); err != nil {
		return err
	}
	if renew {
		if err := p.s.prepareRenewal(sctx, p.s.sessionGrant(ss), ss.sniffedManifestFor(raw), p.renewalPositions); err != nil {
			return err
		}
	}
	p.mu.Lock()
	info, dec, cut := p.info, p.dec, p.cut
	p.mu.Unlock()
	if probe {
		// ffprobe can reload a live list twice in each of its two passes.
		// The opening read already has the answer for this target interval.
		grant := p.s.sessionGrant(ss)
		if grant != nil {
			grant.beginBackupProbe(ss.sniffedManifestFor(raw))
		}
		probed, err := p.s.probeSessionInput(sctx, ss)
		if grant != nil {
			grant.emptyProbe.Store(nil)
		}
		if err != nil {
			return err
		}
		if probed == nil || probed.Video() == nil {
			return &TuneError{Code: "no_video", Stage: "probe", cause: core.ErrNotAvailable}
		}
		info = *probed
		info.Duration = 0
		dec, cut, _ = p.s.relayPlan(ss, info)
		dec = p.keepAudio(info, dec)
	}
	err = p.start(sctx, info, dec, cut, false, !renew)
	started = err == nil
	if started {
		p.renewalPositions = relaySourcePositions{}
		ss.mu.Lock()
		ss.info.ActiveSourceID = src.ID
		ss.mu.Unlock()
	}
	return err
}

// grantDirectInput grants a Direct session's input. The tune's sniff and
// probe and any relay started later all read through this one grant, and it
// is reserve-aware from the start: a relay joins its input as deep as the
// channel's stability reserve allows (an HLS provider's trimmed backlog, or
// what a TS tap holds, such as a connect burst) without a second provider
// connection. The lead covers the first owned playlist's window, so the
// reserve is still whole once that window is out. With no reserve (Fastest)
// it is the plain live-edge grant.
func (s *Service) grantDirectInput(ss *session, src StreamSource, headers http.Header) error {
	return s.grantSteadyInputLead(ss, src, headers, s.latencyPolicy().TargetLatency())
}
