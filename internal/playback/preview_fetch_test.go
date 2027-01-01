package playback

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type previewTestSource struct {
	core.MediaSource
	core.PreviewFiller
	key        string
	first, end int64
	delivery   core.SourceDelivery
}

func (p *previewTestSource) PreviewService() string { return p.key }
func (p *previewTestSource) PreviewReserve(from, end int64) bool {
	return from >= p.first && end <= p.end && end > from
}
func (p *previewTestSource) SourceDelivery() core.SourceDelivery { return p.delivery }
func (p *previewTestSource) Size() int64                         { return 100000000 }

const previewTestInput = "/src/play/one"

func previewTestPlay(now time.Time) (*Manager, *session, *previewTestSource) {
	src := &previewTestSource{key: "one", first: 40000000, end: 45000000, delivery: core.SourceDelivery{Bytes: 5000000, Fetches: 4, Busy: 4 * time.Second}}
	s := &session{id: "play", decision: core.DecisionDirectPlay, genSince: now.Add(-time.Minute)}
	s.cur = &generation{sess: s, src: src, info: core.MediaInfo{Size: src.Size(), Duration: 100 * time.Second, Keyframes: []core.KeyframePoint{{Time: 40 * time.Second, Offset: src.first}, {Time: 45 * time.Second, Offset: src.end}}}}
	s.exp.pictureAt = s.genSince
	s.mediaBytes.Store(1)
	s.delivery.record(core.SourceDelivery{}, now.Add(-10*time.Second))
	for i := 0; i <= 40; i += 10 {
		previewReport(s, now.Add(time.Duration(i-40)*time.Second), time.Duration(i)*time.Second, "playing")
	}
	m := &Manager{now: func() time.Time { return now }, sessions: map[string]*session{s.id: s}, tokens: map[string]*generation{"play/one": s.cur}}
	return m, s, src
}

func previewReport(s *session, now time.Time, pos time.Duration, state string) {
	s.exp.observe(now, false, pos, state)
	s.observeViewing(now, pos, state, true)
	s.viewerAt, s.viewerPosition, s.viewerState = now, pos, state
}

// Every output needs the same healthy play. Only the proof of reserve differs.
func TestPreviewFetchGate(t *testing.T) {
	now := time.Unix(10000, 0)
	for _, output := range []struct {
		name     string
		kind     core.DecisionKind
		segments bool
	}{
		{"direct", core.DecisionDirectPlay, false}, {"progressive", core.DecisionRemux, false}, {"segments", core.DecisionRemux, true}, {"converted", core.DecisionTranscode, true},
	} {
		for _, tc := range []struct {
			name, reason string
			change       func(*Manager, *session, *previewTestSource, *bufferedHLS)
		}{
			{"ready", "", nil},
			{"download", "inactive", func(_ *Manager, s *session, _ *previewTestSource, _ *bufferedHLS) { s.caps.Download = true }},
			{"ended", "inactive", func(_ *Manager, s *session, _ *previewTestSource, _ *bufferedHLS) { s.closed = true }},
			{"paused", "inactive", func(_ *Manager, s *session, _ *previewTestSource, _ *bufferedHLS) { s.viewerState = "paused" }},
			{"silent", "inactive", func(_ *Manager, s *session, _ *previewTestSource, _ *bufferedHLS) {
				s.viewerAt = now.Add(-31 * time.Second)
			}},
			{"buffering", "inactive", func(_ *Manager, s *session, _ *previewTestSource, _ *bufferedHLS) { s.viewerState = "buffering" }},
			{"opening", "opening", func(m *Manager, _ *session, _ *previewTestSource, _ *bufferedHLS) { m.pendingN++ }},
			{"switch", "opening", func(m *Manager, _ *session, _ *previewTestSource, _ *bufferedHLS) { m.pendingVersionSwitches++ }},
			{"gone", "source", func(_ *Manager, s *session, _ *previewTestSource, _ *bufferedHLS) { s.cur = nil }},
			{"service", "source", func(_ *Manager, _ *session, p *previewTestSource, _ *bufferedHLS) { p.key = "" }},
			{"redirect", "inactive", func(_ *Manager, s *session, _ *previewTestSource, _ *bufferedHLS) { s.redirect.host = "elsewhere" }},
			{"changing", "busy", func(_ *Manager, s *session, _ *previewTestSource, _ *bufferedHLS) { s.failingOver.Store(true) }},
			{"blocked", "busy", func(_ *Manager, s *session, _ *previewTestSource, _ *bufferedHLS) {
				s.cur.reads.begin(now.Add(-2 * time.Second))
			}},
			{"slow encoder", "busy", func(_ *Manager, s *session, _ *previewTestSource, _ *bufferedHLS) { s.encoderSlowChecks++ }},
			{"new generation", "settling", func(_ *Manager, s *session, _ *previewTestSource, _ *bufferedHLS) {
				s.genSince = now.Add(-29 * time.Second)
			}},
			{"seek", "settling", func(_ *Manager, s *session, _ *previewTestSource, _ *bufferedHLS) {
				previewReport(s, now, 70*time.Second, "playing")
			}},
			{"inferred stall", "stall", func(_ *Manager, s *session, _ *previewTestSource, _ *bufferedHLS) {
				s.exp.lastAt = now.Add(-4 * time.Second)
				previewReport(s, now, 40*time.Second, "playing")
			}},
			{"explicit stall", "stall", func(_ *Manager, s *session, _ *previewTestSource, _ *bufferedHLS) {
				s.exp.bufferingSince = now.Add(-4 * time.Second)
				s.exp.observe(now, true, 40*time.Second, "playing")
				s.observeViewing(now, 40*time.Second, "playing", true)
			}},
			{"retry", "busy", func(_ *Manager, s *session, _ *previewTestSource, _ *bufferedHLS) { s.cur.retryPending = true }},
			{"direct jump", "settling", func(_ *Manager, s *session, _ *previewTestSource, _ *bufferedHLS) { s.directRead.since = now }},
			{"output jump", "settling", func(_ *Manager, s *session, _ *previewTestSource, _ *bufferedHLS) { s.speedSeekAt = now }},
			{"no speed", "", func(_ *Manager, s *session, _ *previewTestSource, _ *bufferedHLS) { s.delivery.reset() }},
			{"expired speed", "", func(_ *Manager, s *session, _ *previewTestSource, _ *bufferedHLS) {
				s.delivery.samples[0].at = now.Add(-21 * time.Second)
			}},
			{"slow", "speed", func(m *Manager, s *session, p *previewTestSource, _ *bufferedHLS) {
				p.delivery.Bytes--
				m.speedEvidence(s, s.cur, now)
			}},
			{"short", "reserve", func(_ *Manager, _ *session, p *previewTestSource, h *bufferedHLS) { p.end--; h.buffer.ReadyUntil-- }},
			{"report age", "reserve", func(_ *Manager, s *session, _ *previewTestSource, _ *bufferedHLS) { s.viewerAt = now.Add(-time.Second) }},
			{"unknown", "reserve", func(_ *Manager, s *session, _ *previewTestSource, h *bufferedHLS) {
				s.cur.info.Keyframes = nil
				h.buffer.ReadyUntil = 0
			}},
		} {
			t.Run(output.name+"/"+tc.name, func(t *testing.T) {
				m, s, src := previewTestPlay(now)
				s.decision = output.kind
				h := &bufferedHLS{buffer: core.RecoveryBuffer{Position: 40 * time.Second, ReadyUntil: 45 * time.Second}}
				if output.segments {
					m.deps.HLSLookup = func(string) (core.HLSSession, bool) { return h, true }
				}
				if tc.change != nil {
					tc.change(m, s, src, h)
				}
				before := s.delivery
				want := tc.reason
				if output.name == "progressive" && want == "" {
					want = "reserve"
				}
				if got := m.PreviewFetchReason(previewTestInput); got != want {
					t.Errorf("got %q, want %q", got, want)
				}
				if before != s.delivery {
					t.Error("checking speed recorded a sample")
				}
			})
		}
	}
}

func TestPreviewFetchOtherPlay(t *testing.T) {
	now := time.Unix(10000, 0)
	m, _, _ := previewTestPlay(now)
	_, peer, p := previewTestPlay(now)
	peer.id = "other"
	m.sessions[peer.id] = peer
	for _, tc := range []struct{ state, key, want string }{
		{"playing", "one", ""}, {"buffering", "one", "another play"}, {"buffering", "two", ""}, {"paused", "one", ""},
	} {
		peer.viewerState, p.key = tc.state, tc.key
		if got := m.PreviewFetchReason(previewTestInput); got != tc.want {
			t.Errorf("%+v: %s", tc, got)
		}
	}
}

func TestPreviewFetchEdges(t *testing.T) {
	now := time.Unix(10000, 0)
	m, s, _ := previewTestPlay(now)
	check := func(want string) {
		t.Helper()
		if got := m.PreviewFetchReason(previewTestInput); got != want {
			t.Fatalf("reason %q, want %q", got, want)
		}
	}
	s.previewSince = now.Add(-30*time.Second + time.Nanosecond)
	check("settling")
	s.previewSince = s.previewSince.Add(-time.Nanosecond)
	s.previewStall = now.Add(-2*time.Minute + time.Nanosecond)
	check("stall")
	s.previewStall = s.previewStall.Add(-time.Nanosecond)
	check("")
	b := &bufferedHLS{buffer: core.RecoveryBuffer{ReadyUntil: time.Minute, SeekAt: now.Add(-29 * time.Second)}}
	m.deps.HLSLookup = func(string) (core.HLSSession, bool) { return b, true }
	check("settling")
	b.buffer.SeekAt = now.Add(-30 * time.Second)
	check("")
	b.buffer.Position = 50 * time.Second
	check("reserve")
}

func TestPreviewSmoothReports(t *testing.T) {
	for _, step := range []time.Duration{250 * time.Millisecond, time.Second, 5 * time.Second} {
		t.Run(step.String(), func(t *testing.T) {
			now := time.Unix(10000, 0)
			m, s, _ := previewTestPlay(now)
			previewReport(s, now.Add(-41*time.Second), 0, "paused")
			for d := time.Duration(0); d <= 40*time.Second; d += step {
				previewReport(s, now.Add(d-40*time.Second), d.Truncate(time.Second), "playing")
			}
			if why := m.PreviewFetchReason(previewTestInput); why != "" {
				t.Fatalf("smooth: %s", why)
			}
			for i := 1; i <= 16; i++ {
				previewReport(s, now.Add(time.Duration(i)*250*time.Millisecond), 40*time.Second, "playing")
			}
			m.now = func() time.Time { return now.Add(4 * time.Second) }
			if why := m.PreviewFetchReason(previewTestInput); why != "stall" {
				t.Fatalf("stationary: %s", why)
			}
		})
	}
}

func TestPreviewDirectCoverage(t *testing.T) {
	now := time.Unix(10000, 0)
	m, s, p := previewTestPlay(now)
	s.cur.info.Keyframes = append(s.cur.info.Keyframes, core.KeyframePoint{Time: 52 * time.Second, Offset: 52000000})
	p.first++
	s.noteDirectRead(0, 90000000, p.Size(), now.Add(-time.Minute))
	if got := m.PreviewFetchReason(previewTestInput); got != "reserve" {
		t.Fatalf("old writes counted after seek: %q", got)
	}
}

func TestPreviewMissingOutput(t *testing.T) {
	m, s, _ := previewTestPlay(time.Unix(10000, 0))
	s.decision = core.DecisionRemux
	h := &bufferedHLS{buffer: core.RecoveryBuffer{ReadyUntil: time.Minute}}
	m.deps.HLSLookup = func(string) (core.HLSSession, bool) { return h, false }
	if got := m.PreviewFetchReason(previewTestInput); got != "reserve" {
		t.Fatalf("missing output: %q", got)
	}
}

func TestPreviewPeerHealth(t *testing.T) {
	now := time.Unix(10000, 0)
	for _, tc := range []struct {
		name   string
		block  bool
		change func(*session)
	}{
		{"silent", false, func(s *session) { s.viewerAt = now.Add(-time.Minute); s.slowChecks = 1 }},
		{"redirect", false, func(s *session) { s.redirect.host = "other" }},
		{"download", false, func(s *session) { s.caps.Download = true }},
		{"no reports", false, func(s *session) { s.caps.NoPlaybackTelemetry = true; s.viewerAt = time.Time{} }},
		{"silent and slow", true, func(s *session) { s.caps.NoPlaybackTelemetry = true; s.viewerAt = time.Time{}; s.slowChecks++ }},
		{"started", true, func(s *session) { s.genSince = now.Add(-time.Second); s.viewerAt = time.Time{} }},
		{"jump", true, func(s *session) { s.directRead.since = now }},
		{"slow", true, func(s *session) { s.slowChecks = 1 }},
		{"waiting", true, func(s *session) { s.cur.reads.begin(now.Add(-2 * time.Second)) }},
		{"stall", true, func(s *session) { s.previewStall = now.Add(-time.Minute) }},
		{"missing reserve", false, func(s *session) { s.cur.info.Keyframes = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _, _ := previewTestPlay(now)
			_, s, _ := previewTestPlay(now)
			s.id = "peer"
			m.sessions[s.id] = s
			tc.change(s)
			if got := m.PreviewFetchReason(previewTestInput); (got == "another play") != tc.block {
				t.Fatalf("reason %q", got)
			}
		})
	}
}

func TestPreviewLastMeasurement(t *testing.T) {
	now := time.Unix(10000, 0)
	m, s, p := previewTestPlay(now)
	s.cur.info.BitrateKbps = 6000
	p.delivery.Bytes--
	m.speedEvidence(s, s.cur, now)
	if got := m.PreviewFetchReason(previewTestInput); got != "speed" {
		t.Errorf("file rate: %q", got)
	}
	for i := 1; i <= 25; i++ {
		m.speedEvidence(s, s.cur, now.Add(time.Duration(i)*time.Second))
	}
	m.now = func() time.Time { return now.Add(25 * time.Second) }
	s.viewerAt = m.now()
	if got := m.PreviewFetchReason(previewTestInput); got != "speed" {
		t.Errorf("forgot slow line: %q", got)
	}
	s.resetSpeed(m.now().Add(-time.Minute), 0)
	if got := m.PreviewFetchReason(previewTestInput); got != "" {
		t.Errorf("new source: %q", got)
	}
}

func TestPreviewReportBreaks(t *testing.T) {
	now := time.Unix(10000, 0)
	for _, tc := range []struct {
		name   string
		report func(*session)
	}{
		{"pause", func(s *session) { previewReport(s, now, 40*time.Second, "paused") }},
		{"silence", func(s *session) { s.viewing.from = now.Add(-31 * time.Second) }},
		{"backward", func(s *session) { previewReport(s, now, 41*time.Second, "playing") }},
		{"other speed", func(s *session) {
			for i := 0; i < 40; i++ {
				previewReport(s, now.Add(time.Duration(i-40)*time.Second), 20*time.Second+time.Duration(i)*time.Second/2, "playing")
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, s, _ := previewTestPlay(now)
			tc.report(s)
			previewReport(s, now, 40*time.Second, "playing")
			if got := m.PreviewFetchReason(previewTestInput); got != "settling" {
				t.Fatalf("got %q", got)
			}
		})
	}
}

type previewPeer struct{ core.MediaSource }

type unmeteredPreview struct {
	previewPeer
	core.PreviewFiller
}

func (unmeteredPreview) PreviewReserve(int64, int64) bool { return true }

func (previewPeer) PreviewService() string { return "one" }

func TestPreviewNeedsDelivery(t *testing.T) {
	now := time.Unix(10000, 0)
	m, s, p := previewTestPlay(now)
	s.cur.src = unmeteredPreview{previewPeer{p}, p}
	if got := m.PreviewFetchReason(previewTestInput); got != "source" {
		t.Fatalf("no delivery: %q", got)
	}
	s.cur.src = p
	_, peer, _ := previewTestPlay(now)
	peer.id = "peer"
	peer.cur.src = previewPeer{p}
	peer.slowChecks++
	m.sessions[peer.id] = peer
	if got := m.PreviewFetchReason(previewTestInput); got != "another play" {
		t.Fatalf("ignored wrapped peer: %q", got)
	}
}

// Keep the play's existing viewing credit, seek tolerance and speed window.
// Only previews use elapsed smooth time and require byte-perfect continuity.
func TestPreviewOrdinaryPlayback(t *testing.T) {
	now := time.Unix(1000, 0)
	for _, tc := range []struct{ step, watched time.Duration }{
		{250 * time.Millisecond, 10 * time.Second}, {time.Second, 40 * time.Second}, {5 * time.Second, 40 * time.Second},
	} {
		s := &session{}
		s.exp.pictureAt = now
		for d := time.Duration(0); d <= 40*time.Second; d += tc.step {
			s.observeViewing(now.Add(d), d.Truncate(time.Second), "playing", true)
		}
		s.noteDirectRead(0, 1000, 1<<30, now)
		s.noteDirectRead(1001, 2000, 1<<30, now.Add(time.Second))
		s.delivery.record(core.SourceDelivery{}, now)
		wall, burst := s.delivery.rates(core.SourceDelivery{Bytes: 5000000, Fetches: 4, Busy: 4 * time.Second}, now.Add(10*time.Second), 4*time.Second)
		if s.viewing.watched != tc.watched || s.directRead != (directRead{from: 0, to: 2000, since: now}) || wall != 500000 || burst != 1250000 {
			t.Errorf("step %v: watched %v, reads %+v, rates %v/%v", tc.step, s.viewing.watched, s.directRead, wall, burst)
		}
	}
}

func TestPreviewSpeedSpike(t *testing.T) {
	now := time.Unix(10000, 0)
	m, s, p := previewTestPlay(now)
	p.delivery.Bytes = 4500000
	m.speedEvidence(s, s.cur, now)
	p.delivery.Bytes = 8100000
	p.delivery.Fetches += 6
	p.delivery.Busy += 2 * time.Second
	m.speedEvidence(s, s.cur, now.Add(2*time.Second))
	m.now = func() time.Time { return now.Add(2 * time.Second) }
	s.viewerAt = m.now()
	if got := m.PreviewFetchReason(previewTestInput); got != "speed" {
		t.Fatalf("one burst cleared a slow line: %q", got)
	}
	m.speedEvidence(s, s.cur, m.now())
	if got := m.PreviewFetchReason(previewTestInput); got != "speed" {
		t.Fatalf("same delivery counted twice: %q", got)
	}
	p.delivery.Bytes += 3000000
	p.delivery.Fetches += 6
	p.delivery.Busy += 2 * time.Second
	m.now = func() time.Time { return now.Add(4 * time.Second) }
	s.viewerAt = m.now()
	m.speedEvidence(s, s.cur, m.now())
	if got := m.PreviewFetchReason(previewTestInput); got != "" {
		t.Fatalf("sustained recovery: %q", got)
	}
}
