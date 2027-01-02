package livetv

import (
	"slices"
	"time"
)

// The reserve keeps a raw MPEG-TS input as packet-aligned bytes with a media
// clock beside them, so a reader can be held N seconds behind the live edge
// and a provider reconnect can be spliced in without the reader noticing.
//
// tsSplicer sits between the provider body and the tap's ring:
//
//   - It forwards whole 188-byte packets only, resyncing on garbage, and
//     commits them a video frame at a time: the frame a dying connection
//     cuts short is discarded with the connection, never left torn in the
//     ring. When the picture stops, or takes longer than tsHeldEnd, what is
//     held goes on: the sound beside it is not kept for a picture that
//     doesn't come.
//   - It indexes the stream: a continuous 90 kHz media clock from the PCR
//     (jumps and wraps contribute nothing), and every video random-access
//     point together with the PAT that precedes it, where a new reader can
//     start decoding at once.
//   - After a reconnect it splices the new connection onto the old timeline.
//     When the provider re-sends what was already received (an initial
//     burst from its own buffer) and the stream is the same one, the new
//     connection simply continues after the last committed frame: no
//     repeated content, no rewrite. Otherwise it enters at the new
//     connection's first keyframe (after the old content, when the clocks
//     match), replays the PAT/PMT in front of it, and shifts every PCR, PTS
//     and DTS so the keyframe displays one frame after the last picture.
//     A connection that brings sound and no picture is entered with its sound.
//     Continuity counters are renumbered per PID, and PES that would overlap
//     the old timeline on their PID are dropped.
//
// To every reader (Steady's decoder, a relay's ffmpeg) the reconnect is an
// ordinary cut in one continuous stream: no EOF, no timestamp jump, no
// continuity error.

const (
	tsClockHz   = 90000
	tsWrap      = int64(1) << 33
	tsNoPID     = -1
	tsMarkEvery = tsClockHz / 10 // a time mark at most every 100 ms
	tsHeldLimit = (4 << 20) / tsPacket
	// tsHeldFor is how long packets are held after the last piece of a picture
	// while others arrive, tsHeldEnd how long in all. A pause of the provider
	// counts tsHeldStep at most: the picture it interrupts goes on afterwards.
	tsHeldFor  = 500 * time.Millisecond
	tsHeldEnd  = 1500 * time.Millisecond
	tsHeldStep = 250 * time.Millisecond
	// tsNoPicture is how long a new connection may go on without the start of a
	// picture before it is entered with its sound.
	tsNoPicture = time.Second
	// tsSilence is how long a provider sends nothing before its clock may lie behind a hole,
	// and tsRunning how many pictures in a row, less than a second apart, came before it.
	tsSilence = time.Second
	tsRunning = 10
	// tsEnded is how long a stream is silent while others arrive before a
	// reconnect forgets its times. Half a wrap away, past is future.
	tsEnded      = 10 * time.Second
	tsSeekLimit  = 24 << 20      // give up waiting for a keyframe after this much
	tsPCRMaxStep = 2 * tsClockHz // a larger PCR step is a discontinuity, not playtime
	// tsSameClock is how close two connections' clocks must be to count as
	// one provider timeline.
	tsSameClock = 60 * tsClockHz
)

// tsMark is one index entry. off is the absolute ring offset of a packet.
// clock is the continuous media time at that packet. A key mark is a video
// random-access point; entry is where a reader starting there should begin
// (the PAT before the keyframe, or the keyframe itself).
type tsMark struct {
	off, entry int64
	clock      int64
	key        bool
	anew       bool // the picture's time does not follow from the one before
	format     int  // program format generation (bumped on every PMT change)
}

type tsHeld struct {
	pkt    []byte
	key    bool
	video  bool
	format int
}

type tsSplicer struct {
	pend    []byte // carried partial packet
	synced  bool
	held    []tsHeld      // packets since the last video frame start, not yet committed
	heldFor time.Duration // how long the first of them has waited
	pieceAt time.Duration // heldFor at the picture's last piece
	fedAt   time.Time
	running int           // pictures in a row, less than a second apart
	silence time.Duration // for this long nothing came; until a picture tells what is missing
	resumed time.Time     // when something came again
	waiting []byte        // what came since, before that picture
	// loose: the last picture went on without the start of the next one, so it
	// may be cut short. Nothing is held until the next one starts, and a new
	// connection that sends it again isn't taken to follow it.
	loose bool

	// programme counts the packets of the channel's own streams: sound, picture,
	// text. Stuffing, tables and what is thrown away are not among them.
	programme int64

	// Current epoch's program description.
	pmtPID, pcrPID, videoPID int
	videoType                byte
	pesPIDs                  map[int]bool
	soundPIDs                map[int]bool // of those, by their type
	pat, pmt                 [][]byte     // latest PAT/PMT section packets
	patSection, pmtSection   tsSection
	pmtSig                   string // version and streams of the current PMT
	format                   int    // bumped whenever pmtSig changes

	// Splice state.
	tsCounters
	seeking bool // after a reconnect: waiting for the splice point
	follow  bool // the new connection carries the committed frame: continue after it
	// dedupe waits for the new connection to pass content the readers
	// already have. Worth it only while they still have a reserve to play;
	// a starving reader gets the first keyframe at once instead.
	dedupe    bool
	seekBytes int
	noPicture time.Duration     // how long the new connection has started none
	named     bool              // it has sent something of the program it names
	waitKey   bool              // entered with the sound: the picture joins at a keyframe
	tsOff     int64             // added to PCR/PTS/DTS in this epoch (mod 2^33)
	guard     map[int]int64     // per-PID floor a PES must reach after a splice
	dropPES   map[int]bool      // dropping the rest of a PES that failed the guard
	lastDTS   map[int]int64     // last committed PES DTS (or PTS) per PID, output timeline
	lastStep  map[int]int64     // last positive DTS step per PID
	heard     map[int]time.Time // when the last PES with a time came, per PID
	soundRun  int64             // how long the sound has run since the last picture
	clockPID  int               // the sound that ran beside the last picture, by its times
	behind    int64             // where that sound goes on after a reconnect, output timeline; -1 none
	maxPTS    int64             // highest committed video PTS, output timeline; -1 none
	rebasePTS bool              // first video PTS committed after a splice starts a new high-water mark
	frameDur  int64             // estimated video frame duration, 90 kHz
	// The last committed video PES as the provider sent it: its original
	// DTS and a fingerprint of its first packet, to recognise a re-sent copy.
	lastOrig     int64
	lastPrint    [tsPacket]byte
	haveOrig     bool
	lastVideo    int
	lastVideoOff int64
	// The pictures committed of late, by what they show, and how far a new
	// connection has sent them again. See resent.
	shown tsShown
	again tsAgain
	// behindOld: by its times, the new connection's last picture was shown before.
	behindOld bool
	joined    *tsJoin // how the last new connection was entered, until it is logged
	// The previous connection's program, assumed until the new one's PMT.
	prevVideo int
	prevPES   map[int]bool

	// Evidence for the source history, as the provider sent it.
	inputCC map[int]byte // last continuity counter seen per PID, this connection
	damage  int64        // continuity breaks, transport-error packets, lost sync
	torn    int64        // those of the picture
	lastKey int64        // clock of the last committed keyframe, -1 none
	maxGap  time.Duration
	// Recent gaps for copy cadence, independent of source history reports.
	copyGaps    [8]time.Duration
	copyGapNext int
	// Index.
	clock     int64 // continuous media clock, 90 kHz
	lastPCR   int64 // last committed PCR base, -1 none
	lastMark  int64 // clock of the last time mark
	marked    bool
	lastPAT   int64 // offset of the last PAT committed, -1 none
	haveClock bool
}

func newTSSplicer() *tsSplicer {
	return &tsSplicer{pmtPID: tsNoPID, pcrPID: tsNoPID, videoPID: tsNoPID, pesPIDs: map[int]bool{},
		guard: map[int]int64{}, dropPES: map[int]bool{},
		lastDTS: map[int]int64{}, lastStep: map[int]int64{}, heard: map[int]time.Time{}, clockPID: tsNoPID, behind: -1, maxPTS: -1, lastPCR: -1, lastPAT: -1, frameDur: 3600,
		inputCC: map[int]byte{}, lastKey: -1, prevVideo: tsNoPID}
}

func (s *tsSplicer) cadence() time.Duration { return slices.Max(s.copyGaps[:]) }

// looksTS reports whether b starts (after at most one packet of junk) with
// three packets' worth of sync bytes.
func looksTS(b []byte) bool {
	for i := 0; i < tsPacket && i+2*tsPacket < len(b); i++ {
		if b[i] == 0x47 && b[i+tsPacket] == 0x47 && b[i+2*tsPacket] == 0x47 {
			return true
		}
	}
	return false
}

// reconnect starts a new epoch: the next bytes come from a fresh provider
// connection. The uncommitted tail of the old one (a frame it may have cut
// short) is dropped. dedupe says whether readers can afford to wait for
// re-sent content to pass rather than see it again.
func (s *tsSplicer) reconnect(dedupe bool) {
	if !s.seeking {
		s.forgetOld()
	}
	s.dedupe = dedupe
	s.again = s.shown.again()
	s.pend = s.pend[:0]
	s.held, s.heldFor, s.pieceAt = s.held[:0], 0, 0
	s.running, s.silence, s.waiting = 0, 0, nil
	s.synced = false
	s.seeking = true
	s.follow = false
	s.seekBytes, s.noPicture, s.behindOld = 0, 0, false
	s.named, s.waitKey = false, false
	if s.videoPID != tsNoPID {
		s.prevVideo, s.prevPES = s.videoPID, s.pesPIDs
	}
	s.pat, s.pmt = nil, nil
	s.patSection, s.pmtSection = tsSection{}, tsSection{}
	s.pmtPID, s.pcrPID, s.videoPID, s.videoType = tsNoPID, tsNoPID, tsNoPID, 0
	s.pesPIDs = map[int]bool{}
	s.ccOff = map[int]byte{}
	s.dropPES = map[int]bool{}
	s.inputCC = map[int]byte{}
	s.lastKey = -1
}

// forgetOld drops the times of streams that have ended, and notes where the sound
// goes on. That is the one that ran beside the picture: another may have a clock
// of its own, and never decides.
func (s *tsSplicer) forgetOld() {
	ended := func(p int) bool { return s.fedAt.Sub(s.heard[p]) > tsEnded }
	ref := s.clockPID
	if _, ok := s.lastDTS[ref]; !ok || ended(ref) {
		for p := range s.soundPIDs {
			if _, ok := s.lastDTS[p]; ok && !ended(p) && s.heard[p].After(s.heard[ref]) {
				ref = p
			}
		}
	}
	s.behind = -1
	last, ok := s.lastDTS[ref]
	if ok {
		s.behind = (last + s.stepOf(ref)) % tsWrap
	}
	if ok && s.haveOrig && ended(s.lastVideo) && s.heard[ref].After(s.heard[s.lastVideo]) {
		s.haveOrig, s.maxPTS = false, -1
	}
	for p := range s.lastDTS {
		if ended(p) && p != ref && (p != s.lastVideo || !s.haveOrig) {
			delete(s.lastDTS, p)
			delete(s.lastStep, p)
		}
	}
}

// besidePicture is the sound whose times are the nearest to a picture's.
func (s *tsSplicer) besidePicture(at int64) int {
	best, nearest := s.clockPID, tsWrap
	for p := range s.soundPIDs {
		if last, ok := s.lastDTS[p]; ok {
			d := (last - at + tsWrap) % tsWrap
			if d = min(d, tsWrap-d); d < nearest {
				best, nearest = p, d
			}
		}
	}
	return best
}

// arrive tells when the bytes of the next feed came.
func (s *tsSplicer) arrive(now time.Time) {
	if !s.fedAt.IsZero() {
		step := min(max(now.Sub(s.fedAt), 0), tsHeldStep)
		if len(s.held) > 0 {
			s.heldFor += step
		}
		if s.seeking {
			s.noPicture += step
			s.again.took += step
		}
		if gap := now.Sub(s.fedAt); gap >= tsSilence && !s.seeking && s.silence == 0 && s.running >= tsRunning && s.videoPID == s.lastVideo && s.fedAt.Sub(s.heard[s.lastVideo]) < tsSilence {
			s.silence, s.resumed = gap, now
		}
	}
	s.fedAt = now
}

// carries reports that a packet brings something of the channel itself. A
// channel of one stream alone, a picture without sound, may rest for long: any
// packet counts for it. So does any but stuffing before the program is known,
// and the start of sound or picture that the program doesn't name.
func (s *tsSplicer) carries(pkt []byte, id, pl int) bool {
	if len(s.pesPIDs) == 1 || startsMedia(pkt, pl) {
		return true
	}
	return pl >= 0 && id != 0x1fff && (s.pesPIDs[id] || len(s.pesPIDs) == 0)
}

// startsMedia reports that a packet starts a piece of sound or picture.
func startsMedia(pkt []byte, pl int) bool {
	if pl < 0 || pl+4 > tsPacket || pkt[1]&0x40 == 0 || pkt[pl] != 0 || pkt[pl+1] != 0 || pkt[pl+2] != 1 {
		return false
	}
	sid := pkt[pl+3]
	return sid == 0xbd || sid >= 0xc0 && sid <= 0xef || sid == 0xfd
}

// feed consumes upstream bytes and appends what the ring should receive to
// out. at is the absolute ring offset where out's first new byte will land.
// It returns out and the index marks for the appended packets.
func (s *tsSplicer) feed(p []byte, out []byte, at int64) ([]byte, []tsMark) {
	var marks []tsMark
	base := len(out)
	commit := func() {
		for _, h := range s.held {
			pkt := h.pkt
			s.continuity(pkt)
			if h.video {
				s.shown.add(pkt, s.tsOff)
			}
			anew := s.observe(pkt, h.video)
			off := at + int64(len(out)-base)
			if pid(pkt) == 0 && pkt[1]&0x40 != 0 {
				s.lastPAT = off
			}
			out = append(out, pkt...)
			if s.haveClock && (h.key || anew || !s.marked || s.clock-s.lastMark >= tsMarkEvery) {
				m := tsMark{off: off, entry: off, clock: s.clock, key: h.key, anew: anew, format: h.format}
				if h.key {
					if s.lastKey >= 0 {
						if gap := time.Duration(s.clock-s.lastKey) * time.Second / tsClockHz; gap > 0 && gap <= time.Minute {
							s.maxGap = max(s.maxGap, gap)
							s.copyGaps[s.copyGapNext] = gap
							s.copyGapNext = (s.copyGapNext + 1) % len(s.copyGaps)
						}
					}
					s.lastKey = s.clock
				}
				if h.key && s.lastPAT >= 0 && s.lastPAT <= off {
					m.entry = s.lastPAT
				}
				if !h.key {
					s.lastMark, s.marked = s.clock, true
				}
				marks = append(marks, m)
			}
		}
		clear(s.held)
		s.held, s.heldFor, s.pieceAt = s.held[:0], 0, 0
	}
	queue := func(pkt []byte, key bool) {
		id := pid(pkt)
		if s.videoPID == tsNoPID || id == s.videoPID && pkt[1]&0x40 != 0 {
			// A new frame starts: everything before it is whole.
			commit()
			s.loose = false
		}
		s.held = append(s.held, tsHeld{pkt: pkt, key: key, video: id == s.videoPID, format: s.format})
		if id == s.videoPID && payloadAt(pkt) >= 0 {
			s.pieceAt = s.heldFor
		}
		if s.videoPID == tsNoPID {
			commit()
		} else if s.loose || len(s.held) >= tsHeldLimit || s.heldFor-s.pieceAt >= tsHeldFor || s.heldFor >= tsHeldEnd {
			// The picture stopped, or a broken video PID never announces one.
			commit()
			s.loose = true
		}
	}
	take := func(pkt []byte) {
		if s.silence > 0 {
			s.waiting = append(s.waiting, pkt...)
			if !s.closeHole(pkt, commit) && len(s.waiting) < tsHeldLimit*tsPacket && s.fedAt.Sub(s.resumed) < tsSilence/2 {
				return
			}
			s.silence, pkt = 0, s.waiting
			s.waiting = nil
		}
		for ; len(pkt) > 0; pkt = pkt[tsPacket:] {
			s.packet(pkt[:tsPacket], queue)
		}
	}
	if s.seeking && s.again.fresh {
		s.joinKept(queue)
	}
	if len(p) == 0 {
		return out, marks
	}
	data := p
	if len(s.pend) > 0 {
		need := tsPacket - len(s.pend)
		old := s.silence > 0 && len(s.waiting) == 0 && s.fedAt.Equal(s.resumed) // begun before the silence
		if len(p) < need {
			s.pend = append(s.pend, p...)
			if old {
				s.silence = 0
			}
			return out, marks
		}
		s.pend = append(s.pend, p[:need]...)
		pkt := s.pend
		data = p[need:]
		if pkt[0] == 0x47 && old {
			if s.packet(pkt, queue); s.videoPID != s.lastVideo {
				s.silence = 0 // it was the end of another program's table
			}
		} else if pkt[0] == 0x47 {
			take(pkt)
		} else {
			s.synced = false
		}
		s.pend = s.pend[:0]
	}
	for len(data) > 0 {
		if !s.synced || data[0] != 0x47 {
			if s.synced {
				s.damage++ // lost sync mid-connection
			}
			i := syncAt(data)
			if i < 0 {
				s.pend = s.pend[:0]
				s.synced = false
				return out, marks
			}
			data = data[i:]
			s.synced = true
		}
		if len(data) < tsPacket {
			s.pend = append(s.pend[:0], data...)
			break
		}
		take(data[:tsPacket])
		data = data[tsPacket:]
	}
	return out, marks
}

// syncAt finds a sync byte confirmed by the next packet's, or by the end of
// the buffer when the next packet is not here yet.
func syncAt(b []byte) int {
	for i := range b {
		if b[i] != 0x47 {
			continue
		}
		if i+tsPacket < len(b) {
			if b[i+tsPacket] == 0x47 {
				return i
			}
			continue
		}
		return i
	}
	return -1
}

func pid(pkt []byte) int { return int(pkt[1]&0x1f)<<8 | int(pkt[2]) }

// payloadAt returns the payload start of a packet, or -1 when it has none.
func payloadAt(pkt []byte) int {
	afc := (pkt[3] >> 4) & 3
	at := 4
	if afc&2 != 0 {
		at = 5 + int(pkt[4])
	}
	if afc&1 == 0 || at >= tsPacket {
		return -1
	}
	return at
}

// packet handles one aligned packet. The packet is copied before rewriting.
func (s *tsSplicer) packet(in []byte, queue func([]byte, bool)) {
	pkt := make([]byte, tsPacket)
	copy(pkt, in)
	id := pid(pkt)
	pusi := pkt[1]&0x40 != 0
	pl := payloadAt(pkt)
	s.inspect(pkt, id)
	switch {
	case id == 0:
		if section, packets := s.patSection.feed(pkt, pl, pusi); section != nil && s.parsePAT(section) {
			s.pat = packets
		}
	case id == s.pmtPID:
		if section, packets := s.pmtSection.feed(pkt, pl, pusi); section != nil && s.parsePMT(section) {
			s.pmt = packets
		}
	}
	key := id == s.videoPID && pusi && s.isKey(pkt, pl)
	s.named = s.named || s.pesPIDs[id] && pl >= 0
	unnamed := s.pmt != nil && !s.named && s.noPicture >= tsNoPicture && startsMedia(pkt, pl)
	if s.seeking && (s.seekBytes > 2*tsSeekLimit || unnamed) {
		// A connection without a usable program or keyframe, or with sound and
		// picture its program doesn't name: relay it as is rather than hold the
		// reserve's refill hostage.
		s.seeking, s.tsOff = false, 0
		// Raw timestamps may start a different timeline. A later splice can
		// only anchor against timestamps committed from here on.
		s.maxPTS, s.haveOrig, s.clockPID, s.behind = -1, false, tsNoPID, -1
		clear(s.lastDTS)
		clear(s.lastStep)
		clear(s.guard)
	}
	if s.seeking {
		s.seekBytes += tsPacket
		if s.carries(pkt, id, pl) {
			s.programme++ // it is on its way to its splice point
		}
		switch s.resent(pkt, id, pusi, key) {
		case tsHad:
			s.seekBytes -= tsPacket // only what could have been entered counts
			return
		case tsUnsure:
			s.seekBytes -= tsPacket
			s.again.kept = append(s.again.kept, tsHeld{pkt: pkt, key: key})
			return
		}
		s.joinKept(queue)
	}
	s.join(pkt, key, queue)
}

func (s *tsSplicer) joinKept(queue func([]byte, bool)) {
	kept := s.again.kept
	s.again.kept = nil
	for _, h := range kept {
		s.join(h.pkt, h.key, queue)
	}
}

// join takes a packet to its splice point, and from there on into the stream.
func (s *tsSplicer) join(pkt []byte, key bool, queue func([]byte, bool)) {
	id, pl, pusi := pid(pkt), payloadAt(pkt), pkt[1]&0x40 != 0
	if s.seeking && !s.seek(pkt, pl, id, pusi, key, queue) {
		if s.behindOld && !s.again.fresh {
			s.seekBytes = 0 // what the readers have doesn't count towards giving up
		}
		return
	}
	if s.tsOff != 0 {
		s.shift(pkt, pl)
	}
	if s.pesPIDs[id] && !s.monotonic(pkt, pl, id, pusi) {
		return
	}
	if s.waitKey && id == s.videoPID {
		if s.seekBytes += tsPacket; !key && s.seekBytes <= tsSeekLimit {
			s.programme++
			return
		}
		s.waitKey = false
	}
	if s.carries(pkt, id, pl) {
		s.programme++
	}
	queue(pkt, key)
}

// seek decides whether pkt is where the new connection joins the old
// timeline. It reports true once the splice is made (pkt is then the first
// packet of the new epoch).
func (s *tsSplicer) seek(pkt []byte, pl, id int, pusi, key bool, queue func([]byte, bool)) bool {
	ready := s.pat != nil && s.pmt != nil && s.videoPID != tsNoPID
	video := s.videoPID
	if s.pmt == nil && video == tsNoPID {
		video = s.prevVideo
	}
	if !pusi {
		return false
	}
	if s.again.continued && id == video {
		if s.videoPID == tsNoPID {
			s.videoPID, s.pesPIDs = s.prevVideo, s.prevPES
		}
		s.tsOff = s.again.off
		s.enter(id)
		return true
	}
	if id == video {
		s.noPicture = 0
	}
	pts, dts := pesTimes(pkt, pl)
	if dts < 0 {
		dts = pts
	}
	if id == video && id == s.lastVideo && dts >= 0 && s.haveOrig && !s.again.fresh {
		orig := readTS(pkt[dts:])
		ahead := (orig - s.lastOrig + tsWrap) % tsWrap
		same := ahead < tsSameClock || tsWrap-ahead < tsSameClock
		s.behindOld = false
		if s.follow {
			// The previous frame was the last committed one, re-sent: this
			// one continues it on the provider's own timeline.
			s.follow = false
			if ahead > 0 && ahead < tsSameClock {
				if s.videoPID == tsNoPID {
					s.videoPID, s.pesPIDs = s.prevVideo, s.prevPES
				}
				s.tsOff = s.lastVideoOff
				s.again.goesOn = true
				s.enter(id)
				return true
			}
		}
		if same && ahead == 0 && !s.loose && samePrint(pkt, s.lastPrint[:]) {
			s.follow, s.behindOld = true, true
			return false
		}
		if s.dedupe && same && (ahead == 0 && !s.loose || ahead > tsWrap/2) {
			s.behindOld = true
			return false // content the reader already has
		}
	}
	sound := s.pat != nil && s.pmt != nil && id != s.videoPID && s.noPicture >= tsNoPicture && startsMedia(pkt, pl)
	if sound && id != s.clockPID && (s.soundPIDs[s.clockPID] || len(s.soundPIDs) > 0 && !s.soundPIDs[id]) {
		sound = s.noPicture >= 2*tsNoPicture // rather the sound it goes on behind
	}
	if !ready && !sound || !s.pesPIDs[id] {
		return false
	}
	giveUp := s.seekBytes > tsSeekLimit
	if !key && !giveUp && !sound {
		return false
	}
	if !s.anchor(pkt, pl, id) {
		return false
	}
	s.enter(id)
	if sound {
		s.loose = true
		if s.waitKey = !giveUp && s.videoPID != tsNoPID; s.waitKey {
			s.seekBytes = 0
		}
	}
	for _, psi := range append(append([][]byte{}, s.pat...), s.pmt...) {
		queue(append([]byte(nil), psi...), false)
	}
	return true
}

// closeHole ends the wait after a silence of the provider. The first picture can lie behind
// a hole, because what belongs into the silence is never sent. A player would wait that long
// a second time: the piece over the hole is as long as the silence was. So everything from
// the silence on moves back by what is missing, at most by the silence itself. Where sound
// goes on, nothing is missing, and another program has other clocks.
func (s *tsSplicer) closeHole(pkt []byte, commit func()) bool {
	id, pl := pid(pkt), payloadAt(pkt)
	if id == 0 || id == s.pmtPID {
		same := func(known []byte) bool { return samePrint(pkt, known) }
		return pl >= 0 && !slices.ContainsFunc(s.pat, same) && !slices.ContainsFunc(s.pmt, same)
	}
	if startsMedia(pkt, pl) && (!s.pesPIDs[id] || id == s.lastVideo && pkt[pl+3] < 0xe0) {
		return true
	}
	hole, ok := s.missing(pkt)
	if !ok || id != s.lastVideo || hole < tsClockHz {
		return ok && hole < tsClockHz
	}
	commit() // the picture before the silence
	for b := s.waiting; len(b) > 0; b = b[tsPacket:] {
		if h, ok := s.missing(b[:tsPacket]); ok {
			hole = min(hole, h)
		}
	}
	if hole < tsClockHz {
		return true
	}
	s.tsOff = (s.tsOff - min(hole, int64(s.silence/time.Millisecond)*tsClockHz/1000) + tsWrap) % tsWrap
	s.running = -1 // pictures that go on this far apart are no holes
	for p, v := range s.lastDTS {
		s.guard[p] = (v + 1) % tsWrap // the streams don't end and begin at the very same time
	}
	return true
}

// missing is the time between the last sound or picture of a stream and the one that starts
// in the packet, beyond the usual step.
func (s *tsSplicer) missing(pkt []byte) (int64, bool) {
	last, known := s.lastDTS[pid(pkt)]
	pts, dts := pesTimes(pkt, payloadAt(pkt))
	if dts < 0 {
		dts = pts
	}
	if !known || dts < 0 || pkt[1]&0x40 == 0 {
		return 0, false
	}
	d := (readTS(pkt[dts:]) + s.tsOff - last - s.stepOf(pid(pkt)) + 2*tsWrap) % tsWrap
	if d > tsWrap/2 {
		d -= tsWrap
	}
	return d, true
}

// samePrint compares a packet's payload with a recorded fingerprint;
// continuity counters and adaptation stuffing aside, a re-sent copy of the
// same frame is byte-identical.
func samePrint(pkt, print []byte) bool {
	pl := payloadAt(pkt)
	if pl < 0 || len(print) != tsPacket {
		return false
	}
	ppl := payloadAt(print)
	return ppl >= 0 && string(pkt[pl:]) == string(print[ppl:])
}

// enter finishes a splice. A keyframe entry rewrites timestamps (anchor
// set tsOff); a follow-on entry keeps the old epoch's offset.
func (s *tsSplicer) enter(id int) {
	s.seeking = false
	s.joined = &tsJoin{continued: s.again.continued, sameClock: s.again.clocked, resent: s.again.resent, bytes: s.seekBytes}
	if !s.again.goesOn {
		s.shown.clock++
	}
	s.again = tsAgain{}
	s.rebasePTS = true
	s.guard = map[int]int64{}
	for p, v := range s.lastDTS {
		s.guard[p] = (v + s.stepOf(p)) % tsWrap
	}
	// The video PES that starts the epoch is in order by construction.
	if id == s.videoPID {
		delete(s.guard, id)
	}
	// PES already in progress when the connection started have no header
	// here: drop their continuation packets until each PID's next start.
	for p := range s.pesPIDs {
		s.dropPES[p] = true
	}
}

// tsSection collects one PAT or PMT section starting at the payload pointer.
type tsSection struct {
	data    []byte
	packets [][]byte
	cc      byte
}

func (s *tsSection) feed(pkt []byte, pl int, start bool) ([]byte, [][]byte) {
	if pkt[1]&0x80 != 0 || pkt[3]&0xc0 != 0 {
		*s = tsSection{}
		return nil, nil
	}
	if pl < 0 {
		if start || pkt[3]&0x10 != 0 {
			*s = tsSection{}
		}
		return nil, nil
	}
	cc := pkt[3] & 0x0f
	payload := pkt[pl:]
	if start {
		*s = tsSection{}
		offset := 1 + int(payload[0])
		if offset >= len(payload) {
			return nil, nil
		}
		payload = payload[offset:]
	} else if len(s.data) == 0 {
		return nil, nil
	} else if cc == s.cc {
		return nil, nil
	} else if cc != (s.cc+1)&0x0f {
		*s = tsSection{}
		return nil, nil
	}
	s.cc = cc
	s.data = append(s.data, payload...)
	s.packets = append(s.packets, append([]byte(nil), pkt...))
	if len(s.data) < 3 {
		return nil, nil
	}
	length := int(s.data[1]&0x0f)<<8 | int(s.data[2])
	if length > 1021 || length < 4 {
		*s = tsSection{}
		return nil, nil
	}
	if len(s.data) < 3+length {
		return nil, nil
	}
	section, packets := s.data[:3+length-4], s.packets
	*s = tsSection{}
	return section, packets
}

func (s *tsSplicer) parsePAT(b []byte) bool {
	if len(b) < 8 || b[0] != 0 || (len(b)-8)%4 != 0 {
		return false
	}
	for i := 8; i < len(b); i += 4 {
		prog := int(b[i])<<8 | int(b[i+1])
		if prog != 0 {
			id := int(b[i+2]&0x1f)<<8 | int(b[i+3])
			if id != s.pmtPID {
				s.pmtPID, s.pmt, s.pmtSection = id, nil, tsSection{}
			}
			return true
		}
	}
	return false
}

func (s *tsSplicer) parsePMT(b []byte) bool {
	if len(b) < 12 || b[0] != 2 {
		return false
	}
	info := int(b[10]&0x0f)<<8 | int(b[11])
	start := 12 + info
	if start > len(b) || !tsDescriptors(b[12:start]) {
		return false
	}
	video, vtype := tsNoPID, byte(0)
	pes, sound := map[int]bool{}, map[int]bool{}
	for i := start; i < len(b); {
		if len(b)-i < 5 {
			return false
		}
		st := b[i]
		ep := int(b[i+1]&0x1f)<<8 | int(b[i+2])
		es := int(b[i+3]&0x0f)<<8 | int(b[i+4])
		next := i + 5 + es
		if next > len(b) || !tsDescriptors(b[i+5:next]) {
			return false
		}
		pes[ep] = true
		if tsSoundType(st, b[i+5:next]) {
			sound[ep] = true
		}
		if video == tsNoPID && tsVideoType(st) {
			video, vtype = ep, st
		}
		i = next
	}
	s.pcrPID = int(b[8]&0x1f)<<8 | int(b[9])
	s.pesPIDs, s.soundPIDs = pes, sound
	s.videoPID, s.videoType = video, vtype
	// A changed program (codec, PIDs, version) starts a new format.
	if sig := string(b[5:6]) + string(b[start:]); sig != s.pmtSig {
		if s.pmtSig != "" {
			s.format++
			clear(s.copyGaps[:])
			s.lastKey = -1
		}
		s.pmtSig = sig
	}
	return true
}

func tsDescriptors(b []byte) bool {
	for len(b) > 0 {
		if len(b) < 2 || int(b[1]) > len(b)-2 {
			return false
		}
		b = b[2+int(b[1]):]
	}
	return true
}

// tsSoundType reports sound: by its type, or private data that a descriptor
// marks as AC-3, E-AC-3, DTS, AAC or Opus.
func tsSoundType(t byte, descriptors []byte) bool {
	switch t {
	case 0x03, 0x04, 0x0f, 0x11, 0x1c, 0x80, 0x81, 0x82, 0x83, 0x84, 0x85, 0x87, 0x8a, 0xc1, 0xc2:
		return true
	case 0x06:
		for d := descriptors; len(d) >= 2; d = d[2+int(d[1]):] {
			switch d[0] {
			case 0x6a, 0x7a, 0x7b, 0x7c:
				return true
			case 0x7f: // DVB's extension: DTS-HD, DTS Neural, AC-4, DTS-UHD, but TTML text too
				if d[1] > 0 && (d[2] == 0x0e || d[2] == 0x0f || d[2] == 0x15 || d[2] == 0x21) {
					return true
				}
			case 0x05: // registration
				switch string(d[2 : 2+int(d[1])]) {
				case "AC-3", "EAC3", "Opus", "DTS1", "DTS2", "DTS3":
					return true
				}
			}
		}
	}
	return false
}

func tsVideoType(t byte) bool {
	switch t {
	case 0x01, 0x02, 0x10, 0x1b, 0x24, 0x42, 0xd1, 0xea:
		return true
	}
	return false
}

// isKey reports a video random-access point: the adaptation field's flag,
// or an IDR/IRAP/sequence header at the start of the PES payload.
func (s *tsSplicer) isKey(pkt []byte, pl int) bool {
	if (pkt[3]>>4)&2 != 0 && pkt[4] > 0 && pkt[4] <= tsPacket-5 && pkt[5]&0x40 != 0 {
		return true
	}
	if pl < 0 || pl+9 > tsPacket || pkt[pl] != 0 || pkt[pl+1] != 0 || pkt[pl+2] != 1 {
		return false
	}
	es := pl + 9 + int(pkt[pl+8])
	for i := es; i+3 < tsPacket; i++ {
		if pkt[i] != 0 || pkt[i+1] != 0 || pkt[i+2] != 1 {
			continue
		}
		n := pkt[i+3]
		switch s.videoType {
		case 0x1b:
			if t := n & 0x1f; t == 5 || t == 7 {
				return true
			}
		case 0x24:
			if t := (n >> 1) & 0x3f; t >= 16 && t <= 21 || t >= 32 && t <= 34 {
				return true
			}
		case 0x01, 0x02:
			if n == 0xb3 {
				return true
			}
		}
	}
	return false
}

// findsKeys reports a video codec whose keyframes isKey reads from the picture
// data. Others are only seen when the provider flags them.
func (s *tsSplicer) findsKeys() bool {
	switch s.videoType {
	case 0x01, 0x02, 0x1b, 0x24:
		return s.videoPID != tsNoPID
	}
	return false
}

// pesTimes returns the PES header's PTS and DTS positions in pkt (-1 absent).
func pesTimes(pkt []byte, pl int) (pts, dts int) {
	pts, dts = -1, -1
	if pl < 0 || pl+9 > tsPacket || pkt[pl] != 0 || pkt[pl+1] != 0 || pkt[pl+2] != 1 {
		return
	}
	switch sid := pkt[pl+3]; {
	case sid == 0xbc, sid == 0xbe, sid == 0xbf, sid >= 0xf0 && sid <= 0xf2, sid == 0xf8, sid == 0xff:
		return
	}
	flags := pkt[pl+7] >> 6
	headerBytes := int(pkt[pl+8])
	if pl+14 <= tsPacket && (flags == 2 && headerBytes >= 5 || flags == 3 && headerBytes >= 10) {
		pts = pl + 9
	}
	if flags == 3 && headerBytes >= 10 && pl+19 <= tsPacket {
		dts = pl + 14
	}
	return
}

func readTS(b []byte) int64 {
	return int64(b[0]>>1&7)<<30 | int64(b[1])<<22 | int64(b[2]>>1)<<15 | int64(b[3])<<7 | int64(b[4]>>1)
}

func writeTS(b []byte, v int64) {
	v &= tsWrap - 1
	b[0] = b[0]&0xf1 | byte(v>>29)&0x0e
	b[1] = byte(v >> 22)
	b[2] = b[2]&0x01 | byte(v>>14)&0xfe
	b[3] = byte(v >> 7)
	b[4] = b[4]&0x01 | byte(v<<1)&0xfe
}

// pcrAt returns the position of a packet's PCR, or -1.
func pcrAt(pkt []byte) int {
	if (pkt[3]>>4)&2 == 0 || pkt[4] < 7 || pkt[4] > tsPacket-5 || pkt[5]&0x10 == 0 {
		return -1
	}
	return 6
}

func readPCR(b []byte) int64 {
	return int64(b[0])<<25 | int64(b[1])<<17 | int64(b[2])<<9 | int64(b[3])<<1 | int64(b[4]>>7)
}

func writePCR(b []byte, v int64) {
	v &= tsWrap - 1
	b[0], b[1], b[2], b[3] = byte(v>>25), byte(v>>17), byte(v>>9), byte(v>>1)
	b[4] = b[4]&0x7f | byte(v<<7)&0x80
}

// anchor sets the new epoch's offset from its first packet, id's, so a keyframe
// displays one frame after the last committed picture and decodes after the
// last committed frame. Where the sound went on without the picture, or the
// epoch starts with it, it also comes after all sound. It reports false
// when the packet carries no timestamp to anchor on.
func (s *tsSplicer) anchor(pkt []byte, pl, id int) bool {
	pts, dts := pesTimes(pkt, pl)
	if pts < 0 {
		return false
	}
	if dts < 0 {
		dts = pts
	}
	off, known := int64(0), false
	after := func(last, from int64) { // the latest of them keeps every order
		o := ((last-from)%tsWrap + tsWrap) % tsWrap
		if !known || (o-off+tsWrap)%tsWrap < tsWrap/2 {
			off, known = o, true
		}
	}
	if s.haveOrig {
		// The last committed video can have a different PID from the new PMT.
		after(s.lastOrig+s.lastVideoOff+s.frameDur, readTS(pkt[dts:]))
		if s.maxPTS >= 0 {
			after(s.maxPTS+s.frameDur, readTS(pkt[pts:]))
		}
	}
	if s.behind >= 0 && (s.loose || id != s.videoPID || !s.haveOrig) {
		after(s.behind, readTS(pkt[dts:]))
	}
	s.tsOff = off
	return true
}

// stepOf is the time from one PES of a PID to the next.
func (s *tsSplicer) stepOf(p int) int64 {
	if step := s.lastStep[p]; step > 0 && step <= tsClockHz {
		return step
	}
	return 1
}

// shift moves the packet's PCR, PTS and DTS by the epoch offset.
func (s *tsSplicer) shift(pkt []byte, pl int) {
	if at := pcrAt(pkt); at >= 0 {
		writePCR(pkt[at:], readPCR(pkt[at:])+s.tsOff)
	}
	if pkt[1]&0x40 == 0 || !s.pesPIDs[pid(pkt)] {
		return
	}
	pts, dts := pesTimes(pkt, pl)
	if pts >= 0 {
		writeTS(pkt[pts:], readTS(pkt[pts:])+s.tsOff)
	}
	if dts >= 0 {
		writeTS(pkt[dts:], readTS(pkt[dts:])+s.tsOff)
	}
}

// monotonic drops PES that would step backwards on their PID right after a
// splice (audio muxed ahead of the keyframe). It reports whether to keep pkt.
func (s *tsSplicer) monotonic(pkt []byte, pl, id int, pusi bool) bool {
	if !pusi {
		return !s.dropPES[id]
	}
	floor, guarded := s.guard[id]
	if !guarded {
		delete(s.dropPES, id)
		return true
	}
	pts, dts := pesTimes(pkt, pl)
	at := dts
	if at < 0 {
		at = pts
	}
	if at < 0 {
		return !s.dropPES[id]
	}
	v := readTS(pkt[at:])
	if d := (v - floor + tsWrap) % tsWrap; d > tsWrap/2 {
		s.dropPES[id] = true
		return false
	}
	delete(s.guard, id)
	delete(s.dropPES, id)
	return true
}

type tsCounters struct {
	lastCC map[int]byte // last continuity counter committed per PID
	ccOff  map[int]byte // per-PID adjustment, only after a reconnect
}

// continuity renumbers the packet's continuity counter so each PID stays
// continuous across epochs.
func (s *tsCounters) continuity(pkt []byte) {
	id := pid(pkt)
	if id == 0x1fff {
		return
	}
	cc := pkt[3] & 0x0f
	hasPayload := (pkt[3]>>4)&1 != 0
	// A packet without payload does not count on: it carries the counter of the
	// last one with payload (ISO 13818-1, 2.4.3.3). Some providers send another,
	// and ffmpeg then takes the pictures around it for damaged.
	if last, seen := s.lastCC[id]; seen && !hasPayload && !announcedBreak(pkt) {
		pkt[3] = pkt[3]&0xf0 | last
		return
	}
	off, ok := s.ccOff[id]
	if !ok && s.ccOff != nil {
		if last, seen := s.lastCC[id]; seen {
			next := last
			if hasPayload {
				next = (last + 1) & 0x0f
			}
			off = (next - cc) & 0x0f
		}
		s.ccOff[id] = off
	}
	cc = (cc + off) & 0x0f
	pkt[3] = pkt[3]&0xf0 | cc
	if s.lastCC == nil {
		s.lastCC = make(map[int]byte)
	}
	s.lastCC[id] = cc
}

// observe updates the clock and timestamp history from a committed packet. It reports
// a picture that was away while the sound went on, and whose time then steps back or
// by more than nine seconds. A decoder closes a step back or over ten seconds.
func (s *tsSplicer) observe(pkt []byte, video bool) (anew bool) {
	id := pid(pkt)
	if id == s.pcrPID || s.pcrPID == tsNoPID {
		if at := pcrAt(pkt); at >= 0 {
			v := readPCR(pkt[at:])
			if s.lastPCR >= 0 {
				if d := (v - s.lastPCR + tsWrap) % tsWrap; d <= tsPCRMaxStep {
					s.clock += d
				}
			}
			s.lastPCR = v
			s.haveClock = true
		}
	}
	if pkt[1]&0x40 == 0 || (!video && !s.pesPIDs[id]) {
		return false
	}
	pl := payloadAt(pkt)
	pts, dts := pesTimes(pkt, pl)
	if dts < 0 {
		dts = pts
	}
	if pts < 0 {
		return false
	}
	v := readTS(pkt[dts:])
	if prev, ok := s.lastDTS[id]; ok {
		if d := (v - prev + tsWrap) % tsWrap; d > 0 && d <= tsClockHz {
			s.lastStep[id] = d
			if id == s.clockPID && s.soundPIDs[id] {
				s.soundRun += d
			}
			if video {
				s.running++
			}
			if video && s.haveOrig && id == s.lastVideo && d >= 900 && d <= 9000 {
				s.frameDur = d
			}
		} else {
			if video {
				s.running = 0
			}
			anew = video && s.soundRun > tsClockHz/2 && d > 9*tsClockHz && d < tsWrap-tsClockHz/2
		}
	}
	s.lastDTS[id] = v
	s.heard[id] = s.fedAt
	if s.soundPIDs[id] && !s.soundPIDs[s.clockPID] {
		s.clockPID = id // the first, or the program doesn't name the other any more
	}
	if video {
		s.soundRun = 0
		s.clockPID = s.besidePicture(v)
		p := readTS(pkt[pts:])
		if s.rebasePTS || !s.haveOrig || id != s.lastVideo || (p-s.maxPTS+tsWrap)%tsWrap < tsWrap/2 {
			s.maxPTS = p
		}
		s.rebasePTS = false
		s.lastVideo = id
		s.lastVideoOff = s.tsOff
		s.lastOrig, s.haveOrig = (v-s.tsOff+tsWrap)%tsWrap, true
		// Fingerprint the packet as the provider sent it.
		copy(s.lastPrint[:], pkt)
		if s.tsOff != 0 {
			writeTS(s.lastPrint[pts:], readTS(s.lastPrint[pts:])-s.tsOff)
			if _, d := pesTimes(pkt, pl); d >= 0 {
				writeTS(s.lastPrint[d:], readTS(s.lastPrint[d:])-s.tsOff)
			}
		}
	}
	return anew
}

// announcedBreak reports a discontinuity indicator: the counter may be anything.
func announcedBreak(pkt []byte) bool {
	return (pkt[3]>>4)&2 != 0 && pkt[4] > 0 && pkt[4] <= tsPacket-5 && pkt[5]&0x80 != 0
}

// inspect counts provider damage for the source history: transport-error
// packets and continuity-counter breaks the provider did not announce with
// a discontinuity indicator. Duplicates (a repeated counter) are legal.
func (s *tsSplicer) inspect(pkt []byte, id int) {
	before := s.damage
	defer func() {
		if id == s.videoPID {
			s.torn += s.damage - before
		}
	}()
	if pkt[1]&0x80 != 0 {
		s.damage++
	}
	if id == 0x1fff || (pkt[3]>>4)&1 == 0 {
		return
	}
	cc := pkt[3] & 0x0f
	if last, ok := s.inputCC[id]; ok && !announcedBreak(pkt) && cc != last && cc != (last+1)&0x0f {
		s.damage++
	}
	s.inputCC[id] = cc
}
