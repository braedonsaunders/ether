package vela

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

const (
	defaultTrickplayPollInterval    = time.Second
	defaultTrickplayPublishInterval = 10 * time.Second
	trickplayPointedInterval        = 5 * time.Second // no app asks more often
)

type trickplayOfferKey struct {
	present         bool
	width, height   int
	intervalMs      int64
	count           int
	cols, rows      int
	coverageUntilMs int64
	slots           string
	reachMs         int64
	onDemand        bool
	revision        uint64
}

func trickplayKeyFromOffer(offer frontend.TrickplayOffer) trickplayOfferKey {
	intervalMs := offer.Interval.Milliseconds()
	if offer.Width <= 0 || offer.Height <= 0 || offer.Columns <= 0 || offer.Rows <= 0 || offer.Count <= 0 || intervalMs <= 0 {
		return trickplayOfferKey{}
	}
	coverageUntilMs := offer.CoverageUntil.Milliseconds()
	if coverageUntilMs < 0 {
		coverageUntilMs = 0
	}
	return trickplayOfferKey{
		present:         true,
		width:           offer.Width,
		height:          offer.Height,
		intervalMs:      intervalMs,
		count:           offer.Count,
		cols:            offer.Columns,
		rows:            offer.Rows,
		coverageUntilMs: coverageUntilMs,
		slots:           base64.StdEncoding.EncodeToString(offer.Slots),
		reachMs:         offer.Reach.Milliseconds(),
		onDemand:        offer.OnDemand,
		revision:        offer.Revision,
	}
}

func (k trickplayOfferKey) wire() object {
	wire := object{
		"width":           k.width,
		"height":          k.height,
		"intervalMs":      k.intervalMs,
		"count":           k.count,
		"cols":            k.cols,
		"rows":            k.rows,
		"coverageUntilMs": k.coverageUntilMs,
		"revision":        k.revision,
	}
	if k.slots != "" {
		wire["slots"] = k.slots
	}
	if k.reachMs > 0 {
		wire["reachMs"] = k.reachMs
	}
	if k.onDemand {
		wire["onDemand"] = true
	}
	return wire
}

// has reports whether a slot has a frame of its own.
func (k trickplayOfferKey) has(slot int) bool {
	bits, err := base64.StdEncoding.DecodeString(k.slots)
	return err == nil && slot/8 < len(bits) && bits[slot/8]>>(slot%8)&1 == 1
}

func (i *instance) trickplayPollEvery() time.Duration {
	if i.trickplayPollInterval > 0 {
		return i.trickplayPollInterval
	}
	return defaultTrickplayPollInterval
}

func (i *instance) trickplayPublishThrottle() time.Duration {
	if i.trickplayPublishInterval > 0 {
		return i.trickplayPublishInterval
	}
	return defaultTrickplayPublishInterval
}

func (s *playSession) isTrickplayEligibleLocked() bool {
	if s == nil || !s.ended.IsZero() || s.channelID != "" || s.plan == nil {
		return false
	}
	if s.plan["purpose"] == "preview" || s.plan["media"] == "audio" {
		return false
	}
	if _, extra := s.plan["extraId"]; extra {
		return false
	}
	if _, live := s.plan["live"]; live {
		return false
	}
	return true
}

func (s *playSession) applyTrickplayLocked(key trickplayOfferKey) {
	s.trickplayCurrent = key
	if key.present {
		s.plan["trickplay"] = key.wire()
		return
	}
	delete(s.plan, "trickplay")
}

func (s *playSession) resetTrickplayForSourceLocked() {
	delete(s.plan, "trickplay")
	s.trickplayCurrent = trickplayOfferKey{}
	s.trickplayPublished = trickplayOfferKey{}
	s.trickplayLastPublish = time.Time{}
	s.trickplayGenerating = false
	s.trickplayPointed, s.trickplayPointedTold = 0, time.Time{}
}

// trickplayPointedReadyLocked reports whether the thumbnail that somebody last
// asked for is there and was not told yet.
func (s *playSession) trickplayPointedReadyLocked() bool {
	slot := s.trickplayPointed - 1
	return slot >= 0 && s.trickplayCurrent.has(slot) && !s.trickplayPublished.has(slot)
}

func (s *playSession) shouldPublishTrickplayLocked(wasGenerating, generating bool, now time.Time, throttle time.Duration) bool {
	if s.trickplayCurrent == s.trickplayPublished {
		return false
	}
	if s.trickplayCurrent.present != s.trickplayPublished.present {
		return true
	}
	if wasGenerating && !generating {
		return true
	}
	if s.trickplayPointedReadyLocked() && now.Sub(s.trickplayPointedTold) >= trickplayPointedInterval {
		return true // somebody waits for this one
	}
	return s.trickplayLastPublish.IsZero() || now.Sub(s.trickplayLastPublish) >= throttle
}

// queryTrickplay inspects the session's current trickplay metadata without
// starting generation. ok is true when the broker returned a definitive
// present or absent state, and false on transient/non-NotFound errors.
func (i *instance) queryTrickplay(ctx context.Context, access frontend.SessionAccess, sessionID string) (trickplayOfferKey, bool, bool) {
	tp, ok := i.host.Sessions.(frontend.SessionTrickplay)
	if !ok {
		return trickplayOfferKey{}, false, false
	}
	offer, err := tp.SessionTrickplayOffer(ctx, access, sessionID)
	if err != nil {
		if errors.Is(err, frontend.ErrNotFound) {
			return trickplayOfferKey{}, false, true
		}
		return trickplayOfferKey{}, false, false
	}
	return trickplayKeyFromOffer(offer), offer.Generating, true
}

type trickplayRefresh struct {
	source, seq uint64
}

func (s *playSession) beginTrickplayRefreshLocked() trickplayRefresh {
	s.trickplayRefreshSeq++
	return trickplayRefresh{source: s.source, seq: s.trickplayRefreshSeq}
}

// Definitive absence participates in the same ordering as a present offer.
func (s *playSession) commitTrickplayRefreshLocked(refresh trickplayRefresh, key trickplayOfferKey, generating bool) bool {
	if refresh.source != s.source || refresh.seq <= s.trickplayAppliedSeq || !s.isTrickplayEligibleLocked() {
		return false
	}
	s.trickplayAppliedSeq = refresh.seq
	s.trickplayGenerating = generating
	s.applyTrickplayLocked(key)
	return true
}

func (i *instance) refreshInitialTrickplay(ctx context.Context, access frontend.SessionAccess, sessionID string, s *playSession) {
	i.refreshSessionTrickplay(ctx, access, sessionID, s)
	if s.trickplayCurrent.present {
		s.trickplayPublished = s.trickplayCurrent
		s.trickplayLastPublish = time.Now()
	}
}

func (i *instance) refreshSessionTrickplay(ctx context.Context, access frontend.SessionAccess, sessionID string, s *playSession) {
	s.mu.Lock()
	if !s.isTrickplayEligibleLocked() {
		s.mu.Unlock()
		return
	}
	refresh := s.beginTrickplayRefreshLocked()
	s.mu.Unlock()

	key, generating, ok := i.queryTrickplay(ctx, access, sessionID)
	if !ok {
		return
	}

	s.mu.Lock()
	s.commitTrickplayRefreshLocked(refresh, key, generating)
	s.mu.Unlock()
}

func (i *instance) pollSessionTrickplay(ctx context.Context, viewer *frontend.Viewer, device frontend.Device, sessionID string, s *playSession) {
	s.mu.Lock()
	if !s.ended.IsZero() || s.commandActive || !s.isTrickplayEligibleLocked() {
		s.mu.Unlock()
		return
	}
	refresh := s.beginTrickplayRefreshLocked()
	seek, cursor := s.seek, s.cursor
	accessViewer, accessDevice := s.accessViewer, s.accessDevice
	if accessViewer == nil {
		accessViewer = viewer
	}
	if accessDevice.ID == "" {
		accessDevice = device
	}
	s.mu.Unlock()

	key, generating, ok := i.queryTrickplay(ctx, frontend.SessionAccess{Viewer: accessViewer, Device: accessDevice, Protocol: "vela"}, sessionID)
	if !ok {
		return
	}

	s.mu.Lock()
	wasGenerating := s.trickplayGenerating
	if !s.commandActive && s.seek == seek && s.cursor == cursor &&
		s.commitTrickplayRefreshLocked(refresh, key, generating) &&
		s.shouldPublishTrickplayLocked(wasGenerating, generating, time.Now(), i.trickplayPublishThrottle()) {
		s.publish("plan")
	}
	s.mu.Unlock()
}

func (i *instance) trickplaySheet(w http.ResponseWriter, r *http.Request) {
	v, s := i.session(w, r)
	if s == nil {
		return
	}
	width, ok := parsePositiveDecimalInt(r.PathValue("width"))
	if !ok {
		problem(w, http.StatusNotFound, "not-found", "trickplay_unavailable")
		return
	}
	rawSheet, ok := strings.CutSuffix(r.PathValue("sheet"), ".jpg")
	if !ok {
		problem(w, http.StatusNotFound, "not-found", "trickplay_unavailable")
		return
	}
	index, ok := parseNonNegativeDecimalInt(rawSheet)
	if !ok {
		problem(w, http.StatusNotFound, "not-found", "trickplay_unavailable")
		return
	}
	query := r.URL.Query()
	made := query.Get("made") == "1"
	slot, ok := parseNonNegativeDecimalInt(query.Get("slot"))
	if !ok {
		slot = -1
	}
	s.mu.Lock()
	eligible := s.isTrickplayEligibleLocked()
	sourceGen := s.source
	s.mu.Unlock()
	if !eligible {
		problem(w, http.StatusNotFound, "not-found", "trickplay_unavailable")
		return
	}
	tp, ok := i.host.Sessions.(frontend.SessionTrickplay)
	if !ok {
		problem(w, http.StatusNotFound, "not-found", "trickplay_unavailable")
		return
	}
	id := r.PathValue("id")
	inm := r.Header.Values("If-None-Match")
	var etag string
	res, err := tp.SessionTrickplaySheet(r.Context(), i.access(r, v), id, width, index, made, slot, func(offer frontend.TrickplayOffer) bool {
		etag = trickplayETag(id, sourceGen, offer.Revision, offer.Width, index)
		return etagHeaderMatches(inm, etag)
	})
	if !made && (err == nil || errors.Is(err, frontend.ErrNotAvailable)) {
		s.mu.Lock()
		if offer := s.trickplayCurrent; s.source == sourceGen && offer.present && slot >= 0 && slot < offer.count && slot/(offer.cols*offer.rows) == index {
			s.trickplayPointed = slot + 1
		}
		s.mu.Unlock()
	}
	if err != nil {
		if errors.Is(err, frontend.ErrNotAvailable) {
			w.Header().Set("Retry-After", "1")
			w.Header().Set("Cache-Control", "no-store")
			problem(w, http.StatusServiceUnavailable, "unavailable", "trickplay_pending")
			return
		}
		if errors.Is(err, frontend.ErrNotFound) {
			problem(w, http.StatusNotFound, "not-found", "trickplay_unavailable")
			return
		}
		i.failFor(w, v, err, r)
		return
	}
	s.mu.Lock()
	stillCurrent := s.isTrickplayEligibleLocked() && s.source == sourceGen
	s.mu.Unlock()
	if !stillCurrent {
		problem(w, http.StatusNotFound, "not-found", "trickplay_unavailable")
		return
	}
	if etag == "" {
		etag = trickplayETag(id, sourceGen, res.Offer.Revision, res.Offer.Width, index)
	}
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Set("ETag", etag)
	w.Header().Set("Vary", "Authorization, X-Vela-Device-Id")
	if res.Fallback {
		w.Header().Set("X-Ether-Trickplay-Fallback", "true")
	} else {
		w.Header().Set("X-Ether-Trickplay-Fallback", "false")
	}
	if res.NotModified {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Content-Length", strconv.Itoa(len(res.Body)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(res.Body)
}

func trickplayETag(sessionID string, sourceGen, revision uint64, width, sheet int) string {
	return fmt.Sprintf(`"trickplay-%s-%d-%d-%d-%d"`, hash(sessionID)[:16], sourceGen, revision, width, sheet)
}

func etagHeaderMatches(values []string, tag string) bool {
	for _, header := range values {
		for _, candidate := range strings.Split(header, ",") {
			trimmed := strings.TrimSpace(candidate)
			if trimmed == "*" || trimmed == tag || strings.TrimPrefix(trimmed, "W/") == tag {
				return true
			}
		}
	}
	return false
}

func parsePositiveDecimalInt(raw string) (int, bool) {
	if len(raw) == 0 || raw[0] < '1' || raw[0] > '9' {
		return 0, false
	}
	for idx := 1; idx < len(raw); idx++ {
		if raw[idx] < '0' || raw[idx] > '9' {
			return 0, false
		}
	}
	v, err := strconv.Atoi(raw)
	return v, err == nil && v > 0
}

func parseNonNegativeDecimalInt(raw string) (int, bool) {
	if raw == "0" {
		return 0, true
	}
	return parsePositiveDecimalInt(raw)
}
