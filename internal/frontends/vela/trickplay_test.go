package vela

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/sessions"
	"github.com/braedonsaunders/ether/internal/transcode"
	"github.com/braedonsaunders/ether/internal/trickplay"
	_ "modernc.org/sqlite"
)

type tpFakeRunner struct {
	frame []byte
	calls atomic.Int32
}

func (r *tpFakeRunner) Run(_ context.Context, cmd transcode.Command) error {
	r.calls.Add(1)
	_, err := cmd.Stdout.Write(r.frame)
	return err
}

func (r *tpFakeRunner) Start(transcode.Command) (transcode.Process, error) {
	return nil, core.ErrNotAvailable
}

type tpBrokerPlaybackFake struct {
	core.Playback
	mu        sync.Mutex
	sessions  map[string]*core.PlaySession
	durations map[core.RatingKey]time.Duration
	releases  map[core.RatingKey]string
}

func (p *tpBrokerPlaybackFake) Prepare(_ context.Context, u *core.User, key core.RatingKey, caps core.ClientCaps) (*core.PlaySession, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sessions == nil {
		p.sessions = map[string]*core.PlaySession{}
	}
	rel := p.releases[key]
	if rel == "" {
		rel = fmt.Sprintf("rel-%d", key)
	}
	id := fmt.Sprintf("vod-%d-%d-%s", u.ID, key, rel)
	ps := &core.PlaySession{
		ID:         id,
		UserID:     u.ID,
		Key:        key,
		ClientID:   caps.ClientID,
		Resolution: &core.Resolution{Release: core.Release{ID: rel}},
		Info: core.MediaInfo{
			Container: "mp4",
			Duration:  p.durations[key],
			Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080},
				{Index: 1, Type: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Default: true},
			},
		},
	}
	p.sessions[id] = ps
	return ps, nil
}

func (p *tpBrokerPlaybackFake) Session(id string) (*core.PlaySession, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s, ok := p.sessions[id]
	return s, ok
}

func (p *tpBrokerPlaybackFake) Sessions() []*core.PlaySession {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]*core.PlaySession, 0, len(p.sessions))
	for _, s := range p.sessions {
		out = append(out, s)
	}
	return out
}

func (p *tpBrokerPlaybackFake) InputURL(id string) string { return "http://127.0.0.1/input/" + id }
func (p *tpBrokerPlaybackFake) Stop(id string) {
	p.mu.Lock()
	delete(p.sessions, id)
	p.mu.Unlock()
}
func (p *tpBrokerPlaybackFake) MarkSurfaceOpened(string) bool   { return true }
func (p *tpBrokerPlaybackFake) MarkSurfacePrepared(string) bool { return true }
func (p *tpBrokerPlaybackFake) PrepareSurface(ctx context.Context, u *core.User, key core.RatingKey, caps core.ClientCaps, _ string, _ bool) (*core.PlaySession, error) {
	return p.Prepare(ctx, u, key, caps)
}
func (p *tpBrokerPlaybackFake) SessionForSurface(string, int64, string, core.RatingKey, string, bool) (*core.PlaySession, bool) {
	return nil, false
}

func solidJPEG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 75}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type allSessions = frontend.Sessions

type sheetReads struct {
	allSessions
	frontend.PlayingReleaseReader
	made []bool
	slot []int
	err  error
}

func (s *sheetReads) SessionTrickplayOffer(ctx context.Context, a frontend.SessionAccess, id string) (frontend.TrickplayOffer, error) {
	return s.allSessions.(frontend.SessionTrickplay).SessionTrickplayOffer(ctx, a, id)
}

func (s *sheetReads) SessionTrickplaySheet(ctx context.Context, a frontend.SessionAccess, id string, width, index int, made bool, slot int, unchanged func(frontend.TrickplayOffer) bool) (frontend.TrickplaySheetResult, error) {
	s.made, s.slot = append(s.made, made), append(s.slot, slot)
	if s.err != nil {
		return frontend.TrickplaySheetResult{}, s.err
	}
	return s.allSessions.(frontend.SessionTrickplay).SessionTrickplaySheet(ctx, a, id, width, index, made, slot, unchanged)
}

// The thumbnail somebody points at is told at once, the others at intervals.
func TestTrickplayPointedIsToldAtOnce(t *testing.T) {
	now := time.Now()
	key := func(revision uint64, slots ...byte) trickplayOfferKey {
		return trickplayOfferKey{present: true, revision: revision, slots: base64.StdEncoding.EncodeToString(slots)}
	}
	for _, c := range []struct {
		name      string
		pointed   int
		told, now trickplayOfferKey
		want      bool
	}{
		{"it is there", 9, key(1, 1), key(2, 1, 2), true},
		{"the first place", 0, key(1, 2), key(2, 3), true},
		{"another one is there", 9, key(1, 1), key(2, 1, 4), false},
		{"it was told, more is there", 9, key(2, 1, 2), key(3, 1, 6), false},
		{"nobody points", -1, key(1), key(2, 1), false},
		{"nothing is there", 9, key(1), key(2), false},
	} {
		s := &playSession{trickplayPointed: c.pointed + 1, trickplayPublished: c.told, trickplayCurrent: c.now, trickplayLastPublish: now}
		if got := s.shouldPublishTrickplayLocked(true, true, now.Add(time.Second), time.Minute); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

// It is told so at most every five seconds, however often somebody asks.
func TestTrickplayPointedKeepsAPace(t *testing.T) {
	now := time.Now()
	slots := func(n byte) trickplayOfferKey {
		return trickplayOfferKey{present: true, revision: uint64(n), slots: base64.StdEncoding.EncodeToString([]byte{n})}
	}
	s := &playSession{plan: object{"sessionId": "s"}, signal: make(chan struct{}), trickplayPublished: slots(1), trickplayLastPublish: now, trickplayCurrent: slots(3), trickplayPointed: 2}
	tell := func(after time.Duration) bool {
		return s.shouldPublishTrickplayLocked(true, true, s.trickplayLastPublish.Add(after), time.Minute)
	}
	if !tell(0) {
		t.Error("the first is not told")
	}
	s.publishPlanState("plan")
	if s.trickplayPointed != 0 || s.trickplayPointedTold.IsZero() || s.trickplayPublished != slots(3) {
		t.Errorf("told, but %d is still noted", s.trickplayPointed)
	}
	s.trickplayPointed, s.trickplayCurrent = 3, slots(7)
	if tell(4*time.Second) || !tell(5*time.Second) {
		t.Error("the second is not told after five seconds")
	}
	s.resetTrickplayForSourceLocked()
	if s.trickplayPointed != 0 || !s.trickplayPointedTold.IsZero() {
		t.Error("another source inherits it")
	}
}

func TestVelaTrickplayPlanAndSheetRoute(t *testing.T) {
	ctx := context.Background()
	const thumbW, thumbH = 32, 18
	fallbackJPG := solidJPEG(t, thumbW, thumbH, color.RGBA{R: 120, G: 30, B: 30, A: 255})
	realJPG := solidJPEG(t, thumbW, thumbH, color.RGBA{R: 30, G: 140, B: 60, A: 255})

	runner := &tpFakeRunner{frame: realJPG}
	thumbs := transcode.NewThumbnails(transcode.ThumbOptions{
		Runner:     runner,
		FFmpeg:     "ffmpeg",
		Interval:   10 * time.Second,
		Width:      thumbW,
		BatchPause: time.Millisecond,
	})
	owner := trickplay.New(thumbs)
	t.Cleanup(func() { _ = owner.Close() })

	keyCold := core.MovieKey(101)
	keyUnknownDur := core.MovieKey(102)
	keyReady := core.MovieKey(103)
	keyWide := core.MovieKey(104)

	pb := &tpBrokerPlaybackFake{
		durations: map[core.RatingKey]time.Duration{
			keyCold:       25 * time.Second,
			keyUnknownDur: 0,
			keyReady:      25 * time.Second,
			keyWide:       110 * time.Second,
		},
		releases: map[core.RatingKey]string{
			keyCold:       "rel-cold",
			keyUnknownDur: "rel-nodur",
			keyReady:      "rel-ready",
			keyWide:       "rel-wide",
		},
	}

	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	events := sessions.NewEventBus(nil, active)
	t.Cleanup(events.Close)
	broker, err := sessions.NewBroker(sessions.BrokerDeps{
		Trickplay:    owner.Borrow(),
		Events:       events,
		Playback:     pb,
		Progress:     mvBrokerProgressFake{},
		ActiveViewer: active,
		CanPlay:      func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit: func(*core.Viewer) int { return 0 },
		OnTimeline:   func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
			return &core.Title{Key: k, Type: core.TypeMovie, Title: "Movie"}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { broker.Close(ctx) })

	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE vela_replays(key TEXT PRIMARY KEY,digest TEXT NOT NULL,response BLOB,expires INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}

	bound := sessions.BindSurface(broker, "vela")
	sheets := &sheetReads{
		allSessions:          bound,
		PlayingReleaseReader: bound.(frontend.PlayingReleaseReader),
	}
	host := frontend.Host{
		Identity:     mvMultiIdentityFake{},
		Experience:   frontendtest.Experience{},
		Sessions:     sheets,
		Capabilities: frontendtest.Capabilities{},
	}
	inst, err := (Frontend{DB: db, ReplayKey: make([]byte, 32)}).Mount(ctx, host)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close(ctx) })
	velaInst := inst.(*instance)
	velaInst.trickplayPollInterval = 10 * time.Millisecond
	handler := inst.Handler()

	var idemSeq int
	callJSON := func(token, devID, method, path string, payload object) (*httptest.ResponseRecorder, map[string]any) {
		t.Helper()
		var body *bytes.Reader
		if payload != nil {
			if method == http.MethodPost {
				idemSeq++
				payload["idempotencyKey"] = fmt.Sprintf("idem-%d", idemSeq)
			}
			b, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			body = bytes.NewReader(b)
		} else {
			body = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, body)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if devID != "" {
			req.Header.Set("X-Vela-Device-Id", devID)
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		var out map[string]any
		if len(w.Body.Bytes()) > 0 {
			_ = json.Unmarshal(w.Body.Bytes(), &out)
		}
		return w, out
	}

	clientPayload := func(devID string) object {
		return object{
			"device":           object{"id": devID},
			"protocolVersions": []int{1},
			"containers":       []string{"mp4"},
			"videoCodecs":      []string{"h264"},
			"audioCodecs":      []string{"aac"},
			"hls":              true,
			"mse":              true,
		}
	}

	// 1. Cold title: no eager generation on plan; plan.trickplay omitted.
	w, coldPlan := callJSON("tok-1", "dev-cold", "POST", "/vela/v0/playback", object{
		"titleId": ids.RatingKeyGUID(keyCold),
		"client":  clientPayload("dev-cold"),
	})
	if w.Code != 200 {
		t.Fatalf("cold playback status=%d body=%s", w.Code, w.Body.String())
	}
	if _, exists := coldPlan["trickplay"]; exists {
		t.Fatalf("expected plan.trickplay omitted before thumbnails exist, got %v", coldPlan["trickplay"])
	}
	if got := runner.calls.Load(); got != 0 {
		t.Fatalf("plan request started thumbnail generation: %d ffmpeg calls", got)
	}

	// 2. Unknown duration: omitted even if fallback exists.
	noDurKey := core.TrickplayCacheKey(&core.PlaySession{Key: keyUnknownDur, Resolution: &core.Resolution{Release: core.Release{ID: "rel-nodur"}}})
	thumbs.SetTrickplayFallback(noDurKey, fallbackJPG)
	w, noDurPlan := callJSON("tok-1", "dev-nodur", "POST", "/vela/v0/playback", object{
		"titleId": ids.RatingKeyGUID(keyUnknownDur),
		"client":  clientPayload("dev-nodur"),
	})
	if w.Code != 200 {
		t.Fatalf("unknown-duration playback status=%d body=%s", w.Code, w.Body.String())
	}
	if _, exists := noDurPlan["trickplay"]; exists {
		t.Fatalf("expected plan.trickplay omitted when duration unknown, got %v", noDurPlan["trickplay"])
	}

	// 3. Fallback already cached: plan.trickplay present immediately at plan time
	// without starting generation or requiring observations.
	readyKey := core.TrickplayCacheKey(&core.PlaySession{Key: keyReady, Resolution: &core.Resolution{Release: core.Release{ID: "rel-ready"}}})
	thumbs.SetTrickplayFallback(readyKey, fallbackJPG)

	w, plan := callJSON("tok-1", "dev-1", "POST", "/vela/v0/playback", object{
		"titleId": ids.RatingKeyGUID(keyReady),
		"client":  clientPayload("dev-1"),
	})
	if w.Code != 200 {
		t.Fatalf("ready playback status=%d body=%s", w.Code, w.Body.String())
	}
	sessionID, _ := plan["sessionId"].(string)
	if sessionID == "" {
		t.Fatalf("missing sessionId in plan: %v", plan)
	}
	if got := runner.calls.Load(); got != 0 {
		t.Fatalf("ready plan started thumbnail generation: %d ffmpeg calls", got)
	}
	tp, ok := plan["trickplay"].(map[string]any)
	if !ok {
		t.Fatalf("expected plan.trickplay from plan time, got %v", plan)
	}
	wantInt := func(m map[string]any, field string, want float64) {
		t.Helper()
		if got, ok := m[field].(float64); !ok || got != want {
			t.Fatalf("trickplay.%s = %v, want %v (full=%v)", field, m[field], want, m)
		}
	}
	wantInt(tp, "width", thumbW)
	wantInt(tp, "height", thumbH)
	wantInt(tp, "intervalMs", 10000)
	wantInt(tp, "count", 3) // ceil(25000 / 10000)
	wantInt(tp, "cols", 5)
	wantInt(tp, "rows", 2)
	wantInt(tp, "coverageUntilMs", 0)
	if _, there := tp["slots"]; there || tp["onDemand"] != nil {
		t.Fatalf("a still of the title counts as a frame, or this server makes frames when asked: %v", tp)
	}
	initialRev, _ := tp["revision"].(float64)
	if initialRev < 1 {
		t.Fatalf("expected positive revision, got %v", tp["revision"])
	}

	// Snapshot carries plan.trickplay too.
	w, snap := callJSON("tok-1", "dev-1", "GET", "/vela/v0/sessions/"+sessionID, nil)
	if w.Code != 200 {
		t.Fatalf("snapshot status=%d body=%s", w.Code, w.Body.String())
	}
	snapPlan, _ := snap["plan"].(map[string]any)
	if _, ok := snapPlan["trickplay"].(map[string]any); !ok {
		t.Fatalf("expected SessionSnapshot.plan.trickplay, got %v", snapPlan)
	}

	getSheet := func(token, devID, path, inm string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if devID != "" {
			req.Header.Set("X-Vela-Device-Id", devID)
		}
		if inm != "" {
			req.Header.Set("If-None-Match", inm)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}

	sheetURL := fmt.Sprintf("/vela/v0/sessions/%s/trickplay/%d/0.jpg", sessionID, thumbW)

	// 4. Route 200 with fallback header, strong ETag, private cache-control, valid JPEG.
	res200 := getSheet("tok-1", "dev-1", sheetURL, "")
	if res200.Code != http.StatusOK {
		t.Fatalf("sheet 200 status=%d body=%s", res200.Code, res200.Body.String())
	}
	if ct := res200.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Fatalf("Content-Type=%q, want image/jpeg", ct)
	}
	if cc := res200.Header().Get("Cache-Control"); cc != "private, no-cache" {
		t.Fatalf("Cache-Control=%q, want private, no-cache", cc)
	}
	if fb := res200.Header().Get("X-Ether-Trickplay-Fallback"); fb != "true" {
		t.Fatalf("X-Ether-Trickplay-Fallback=%q, want true", fb)
	}
	etag1 := res200.Header().Get("ETag")
	if !strings.HasPrefix(etag1, `"`) || !strings.HasSuffix(etag1, `"`) {
		t.Fatalf("expected strong ETag, got %q", etag1)
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(res200.Body.Bytes()))
	if err != nil {
		t.Fatalf("decode sheet JPEG: %v", err)
	}
	if cfg.Width != thumbW*5 || cfg.Height != thumbH*2 {
		t.Fatalf("sheet dimensions = %dx%d, want %dx%d", cfg.Width, cfg.Height, thumbW*5, thumbH*2)
	}

	// 5. Conditional 304 with matching If-None-Match.
	res304 := getSheet("tok-1", "dev-1", sheetURL, etag1)
	if res304.Code != http.StatusNotModified {
		t.Fatalf("conditional status=%d, want 304", res304.Code)
	}
	if res304.Body.Len() != 0 {
		t.Fatalf("304 returned non-empty body (%d bytes)", res304.Body.Len())
	}
	if res304.Header().Get("ETag") != etag1 || res304.Header().Get("Cache-Control") != "private, no-cache" || res304.Header().Get("X-Ether-Trickplay-Fallback") != "true" {
		t.Fatalf("304 headers=%v", res304.Header())
	}

	// 6. Auth 401 and isolation/bounds 404.
	if w := getSheet("", "dev-1", sheetURL, ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("missing bearer status=%d, want 401", w.Code)
	}
	if w := getSheet("tok-1", "", sheetURL, ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("missing device status=%d, want 401", w.Code)
	}
	for name, tc := range map[string]struct{ tok, dev, path string }{
		"other viewer":     {"tok-2", "dev-1", sheetURL},
		"other device":     {"tok-1", "dev-other", sheetURL},
		"unknown session":  {"tok-1", "dev-1", fmt.Sprintf("/vela/v0/sessions/missing/trickplay/%d/0.jpg", thumbW)},
		"wrong width":      {"tok-1", "dev-1", fmt.Sprintf("/vela/v0/sessions/%s/trickplay/%d/0.jpg", sessionID, thumbW+1)},
		"sheet past count": {"tok-1", "dev-1", fmt.Sprintf("/vela/v0/sessions/%s/trickplay/%d/1.jpg", sessionID, thumbW)},
		"bad extension":    {"tok-1", "dev-1", fmt.Sprintf("/vela/v0/sessions/%s/trickplay/%d/0.png", sessionID, thumbW)},
	} {
		if w := getSheet(tc.tok, tc.dev, tc.path, ""); w.Code != http.StatusNotFound {
			t.Fatalf("%s: status=%d, want 404", name, w.Code)
		}
	}

	// 7. Seed real frames in the fixture after verifying playback does not generate them. Real frames fill
	// all 3 slots, advancing coverageUntilMs to duration and revision monotonically,
	// flipping X-Ether-Trickplay-Fallback to false, and invalidating the old ETag.
	w, _ = callJSON("tok-1", "dev-1", "POST", "/vela/v0/sessions/"+sessionID+"/observations", object{
		"sourceGeneration": 1,
		"seekGeneration":   1,
		"sequence":         1,
		"positionSeconds":  25.0,
		"state":            "playing",
		"selectedPathId":   "primary",
	})
	if w.Code != 200 {
		t.Fatalf("observation status=%d body=%s", w.Code, w.Body.String())
	}

	if got := runner.calls.Load(); got != 0 {
		t.Fatalf("playback observation started preview extraction: %d ffmpeg calls", got)
	}
	thumbs.EnsureTrickplay(ctx, core.TrickplaySource{
		ReleaseID: readyKey, InputURL: "fixture", Info: core.MediaInfo{Duration: 25 * time.Second},
		AvailableUntil: 25 * time.Second,
	})

	deadline := time.Now().Add(3 * time.Second)
	for {
		st, ok := thumbs.TrickplayState(readyKey, 25*time.Second)
		if ok && st.CoverageUntil == 25*time.Second && !st.Generating {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for real trickplay frames (calls=%d)", runner.calls.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}

	w, snap2 := callJSON("tok-1", "dev-1", "GET", "/vela/v0/sessions/"+sessionID, nil)
	if w.Code != 200 {
		t.Fatalf("snapshot after extraction status=%d", w.Code)
	}
	tp2 := snap2["plan"].(map[string]any)["trickplay"].(map[string]any)
	wantInt(tp2, "coverageUntilMs", 25000)
	if tp2["slots"] != "Bw==" { // the lowest three bits
		t.Fatalf("slots = %v, want all three", tp2["slots"])
	}
	if rev2, _ := tp2["revision"].(float64); rev2 <= initialRev {
		t.Fatalf("expected monotonic revision > %v, got %v", initialRev, rev2)
	}

	// Old ETag must now return 200 with a fresh ETag and Fallback=false.
	resUpdated := getSheet("tok-1", "dev-1", sheetURL, etag1)
	if resUpdated.Code != http.StatusOK {
		t.Fatalf("stale ETag after real frames status=%d, want 200", resUpdated.Code)
	}
	etag2 := resUpdated.Header().Get("ETag")
	if etag2 == "" || etag2 == etag1 {
		t.Fatalf("expected updated ETag != %q, got %q", etag1, etag2)
	}
	if fb := resUpdated.Header().Get("X-Ether-Trickplay-Fallback"); fb != "false" {
		t.Fatalf("X-Ether-Trickplay-Fallback after real frames=%q, want false", fb)
	}
	if res304New := getSheet("tok-1", "dev-1", sheetURL, etag2); res304New.Code != http.StatusNotModified || res304New.Header().Get("X-Ether-Trickplay-Fallback") != "false" {
		t.Fatalf("new ETag conditional status=%d fb=%q", res304New.Code, res304New.Header().Get("X-Ether-Trickplay-Fallback"))
	}

	t.Run("a frame in sheet B preserves the tag for sheet A", func(t *testing.T) {
		const duration = 110 * time.Second
		key := core.TrickplayCacheKey(&core.PlaySession{Key: keyWide, Resolution: &core.Resolution{Release: core.Release{ID: "rel-wide"}}})
		thumbs.SetTrickplayFallback(key, fallbackJPG)
		w, plan := callJSON("tok-1", "dev-wide", "POST", "/vela/v0/playback", object{
			"titleId": ids.RatingKeyGUID(keyWide),
			"client":  clientPayload("dev-wide"),
		})
		if w.Code != http.StatusOK {
			t.Fatalf("playback plan: %d %s", w.Code, w.Body.String())
		}
		url := func(sheet int) string {
			return fmt.Sprintf("/vela/v0/sessions/%s/trickplay/%d/%d.jpg", plan["sessionId"], thumbW, sheet)
		}
		build := func(until time.Duration) {
			thumbs.EnsureTrickplay(ctx, core.TrickplaySource{
				ReleaseID: key, InputURL: "fixture", Info: core.MediaInfo{Duration: duration}, AvailableUntil: until,
			})
			for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				state, ok := thumbs.TrickplayState(key, duration)
				if ok && state.CoverageUntil == until+10*time.Second && !state.Generating {
					return
				}
				if time.Now().After(deadline) {
					t.Fatalf("coverage after extraction through %v: got %v, generating %v", until, state.CoverageUntil, state.Generating)
				}
			}
		}
		for _, seconds := range []time.Duration{20, 50, 80, 90} {
			build(seconds * time.Second)
		}
		a, b := getSheet("tok-1", "dev-wide", url(0), ""), getSheet("tok-1", "dev-wide", url(1), "")
		if a.Code != http.StatusOK || b.Code != http.StatusOK ||
			a.Header().Get("X-Ether-Trickplay-Fallback") != "false" || b.Header().Get("X-Ether-Trickplay-Fallback") != "true" {
			t.Fatalf("starting sheets: A %d %v, B %d %v", a.Code, a.Header(), b.Code, b.Header())
		}
		build(100 * time.Second)
		tagA, tagB := a.Header().Get("ETag"), b.Header().Get("ETag")
		if changed := getSheet("tok-1", "dev-wide", url(0), tagA); changed.Code != http.StatusNotModified || changed.Header().Get("ETag") != tagA {
			t.Errorf("sheet A changed: %d %v", changed.Code, changed.Header())
		}
		if changed := getSheet("tok-1", "dev-wide", url(1), tagB); changed.Code != http.StatusOK ||
			changed.Header().Get("ETag") == tagB || changed.Header().Get("X-Ether-Trickplay-Fallback") != "false" {
			t.Errorf("sheet B did not change: %d %v", changed.Code, changed.Header())
		}
	})

	// A sheet can be read without asking for what it lacks. It is the same one.
	sheets.made, sheets.slot = nil, nil
	for _, query := range []string{"", "?made=1", "?slot=2", "?slot=-2", "?made=1&slot=1"} {
		if w := getSheet("tok-1", "dev-1", sheetURL+query, ""); w.Code != http.StatusOK || w.Header().Get("ETag") != etag2 {
			t.Fatalf("%q: status=%d, ETag %s, want %s", query, w.Code, w.Header().Get("ETag"), etag2)
		}
	}
	if !slices.Equal(sheets.made, []bool{false, true, false, false, true}) || !slices.Equal(sheets.slot, []int{-1, -1, 2, -1, 1}) {
		t.Fatalf("read with made = %v, slot = %v", sheets.made, sheets.slot)
	}
	// The place in a request counts only when the request does.
	velaInst.mu.Lock()
	playing := velaInst.sessions[sessionID]
	velaInst.mu.Unlock()
	if playing == nil {
		t.Fatal("missing session for the sheet")
	}
	for _, c := range []struct {
		name, device, path string
		err                error
		want               int
	}{
		{"a place of the sheet", "dev-1", sheetURL + "?slot=2", nil, 3},
		{"one that is not there yet", "dev-1", sheetURL + "?slot=2", frontend.ErrNotAvailable, 3},
		{"only what is there", "dev-1", sheetURL + "?made=1&slot=2", nil, 0},
		{"past the end of the film", "dev-1", sheetURL + "?slot=3", nil, 0},
		{"of another sheet", "dev-1", strings.Replace(sheetURL, "/0.jpg", "/1.jpg", 1) + "?slot=2", frontend.ErrNotAvailable, 0},
		{"a huge number", "dev-1", sheetURL + "?slot=9223372036854775807", nil, 0},
		{"another device", "dev-9", sheetURL + "?slot=2", nil, 0},
		{"not allowed", "dev-1", sheetURL + "?slot=2", frontend.ErrForbidden, 0},
	} {
		sheets.err = c.err
		playing.mu.Lock()
		playing.trickplayPointed = 0
		playing.mu.Unlock()
		response := getSheet("tok-1", c.device, c.path, "")
		playing.mu.Lock()
		pointed := playing.trickplayPointed
		playing.mu.Unlock()
		if pointed != c.want {
			t.Errorf("%s: noted %d, want %d (status %d)", c.name, pointed, c.want, response.Code)
		}
	}
	sheets.err = nil

	// 8. Stopping the session invalidates the route even with a matching If-None-Match.
	w, _ = callJSON("tok-1", "dev-1", "POST", "/vela/v0/sessions/"+sessionID+"/commands", object{
		"kind":             "stop",
		"sourceGeneration": 1,
		"seekGeneration":   1,
	})
	if w.Code != 200 {
		t.Fatalf("stop status=%d body=%s", w.Code, w.Body.String())
	}
	if resAfterStop := getSheet("tok-1", "dev-1", sheetURL, etag2); resAfterStop.Code != http.StatusNotFound {
		t.Fatalf("stopped session conditional status=%d, want 404", resAfterStop.Code)
	}
}
