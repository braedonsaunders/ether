package sessions

import (
	"bytes"
	"context"
	"image"
	"image/draw"
	"image/jpeg"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"github.com/braedonsaunders/ether/internal/trickplay"
)

const (
	trickplayColumns = frontend.TrickplayColumns
	trickplayRows    = frontend.TrickplayRows
	trickplayMaxEdge = 640
)

// trickplayGeometry is optional on the borrowed provider. Missing methods
// keep the shared thumbnail defaults (10s, 320px).
type trickplayGeometry interface {
	PreviewInterval() time.Duration
	PreviewWidth() int
}

func trickplayShape(p core.TrickplayProvider) (time.Duration, int) {
	interval, width := 10*time.Second, 320
	if g, ok := p.(trickplayGeometry); ok {
		if g.PreviewInterval() > 0 {
			interval = g.PreviewInterval()
		}
		if g.PreviewWidth() > 0 {
			width = g.PreviewWidth()
		}
	}
	return interval, width
}

func thumbnailCount(duration, interval time.Duration) int {
	if duration <= 0 || interval <= 0 {
		return 0
	}
	count := int(duration / interval)
	if duration%interval != 0 {
		count++
	}
	if count < 1 {
		count = 1
	}
	if count > 100000 {
		return 0
	}
	return count
}

// ensureTrickplay asks the borrowed provider to continue generation for the
// session's current release while holding its shared job lease.
func (b *Broker) ensureTrickplay(ctx context.Context, s *brokerSession, until time.Duration, requests ...core.TrickplayRequest) {
	if b == nil || b.deps.Trickplay == nil || s == nil || s.live || s.playID == "" || b.deps.Playback == nil {
		return
	}
	ps, ok := b.deps.Playback.Session(s.playID)
	if !ok || ps == nil || ps.Resolution == nil || ps.Resolution.Release.ID == "" || (len(ps.Info.Streams) > 0 && ps.Info.Video() == nil) {
		return
	}
	if !b.trickplayBindingCurrent(s, ps) {
		return
	}
	cacheKey := core.TrickplayCacheKey(ps)
	input := b.deps.Playback.InputURL(s.playID)
	currentSource := func() bool {
		latest, exists := b.deps.Playback.Session(s.playID)
		return exists && latest != nil && cacheKey != "" && core.TrickplayCacheKey(latest) == cacheKey && b.deps.Playback.InputURL(s.playID) == input
	}
	if cacheKey == "" {
		return
	}
	if input == "" {
		return
	}
	src := core.TrickplaySource{Current: currentSource, ReleaseID: cacheKey, InputURL: input, Info: ps.Info, AvailableUntil: until}
	if len(requests) > 0 {
		src.Request = &requests[0]
	}
	if _, leased := b.deps.Trickplay.(core.TrickplayLeaser); !leased {
		b.deps.Trickplay.EnsureTrickplay(ctx, src)
		return
	}
	b.mu.Lock()
	current := b.sessions[s.public.ID]
	if current == nil || b.closed || current.playID != s.playID {
		b.mu.Unlock()
		return
	}
	if current.trickplay == nil {
		current.trickplay = &trickplay.Holder{}
	}
	hold := current.trickplay
	b.mu.Unlock()
	err := hold.UpdateIf(ctx, b.deps.Trickplay, src, func() bool {
		b.mu.Lock()
		active := !b.closed && b.sessions[s.public.ID] != nil && b.sessions[s.public.ID].trickplay == hold
		b.mu.Unlock()
		if !active {
			return false
		}
		latest, ok := b.deps.Playback.Session(s.playID)
		return ok && latest != nil && latest.Resolution != nil && core.TrickplayCacheKey(latest) == cacheKey && latest.Failovers == ps.Failovers && latest.DownFailovers == ps.DownFailovers && b.deps.Playback.InputURL(s.playID) == input
	})
	if err != nil && b.deps.OnEventError != nil {
		b.deps.OnEventError(err)
	}
}

func (b *Broker) trickplayBindingCurrent(s *brokerSession, ps *core.PlaySession) bool {
	if s.versionHandle != "" && s.exactRelease == "" {
		return false
	}
	if s.exactRelease != "" && (ps.Resolution == nil || ps.Resolution.Release.ID != s.exactRelease) {
		return false
	}
	if s.sourcePinned && (s.sourceETag == "" || sourceRevision(ps) != s.sourceETag) {
		return false
	}
	return true
}

func (b *Broker) trickplayReady(ctx context.Context, a frontend.SessionAccess, item core.RatingKey, req *core.TrickplayRequest) (string, core.MediaInfo, time.Duration, int, bool) {
	if b == nil || b.deps.Trickplay == nil || item == 0 || a.Viewer == nil || b.deps.Playback == nil {
		return "", core.MediaInfo{}, 0, 0, false
	}
	viewer, err := b.viewer(ctx, a.Viewer)
	if err != nil {
		return "", core.MediaInfo{}, 0, 0, false
	}
	b.mu.Lock()
	candidates := make([]brokerSession, 0, 1)
	for _, s := range b.sessions {
		if s == nil || s.live || s.public.Item != item || s.public.ViewerID != viewer.ID {
			continue
		}
		if a.Protocol != "" && s.public.Protocol != a.Protocol {
			continue
		}
		if a.Device.ID != "" && s.public.Device.ID != a.Device.ID {
			continue
		}
		candidates = append(candidates, *s)
	}
	b.mu.Unlock()
	var best *brokerSession
	var bestInfo core.MediaInfo
	var bestRelease string
	for i := range candidates {
		s := &candidates[i]
		if !b.currentMediaPolicy(ctx, viewer, s) {
			continue
		}
		ps, ok := b.deps.Playback.Session(s.playID)
		if !ok || ps == nil || ps.Resolution == nil || ps.Resolution.Release.ID == "" || (len(ps.Info.Streams) > 0 && ps.Info.Video() == nil) || !b.trickplayBindingCurrent(s, ps) {
			continue
		}
		if best != nil && !s.public.StartedAt.After(best.public.StartedAt) {
			continue
		}
		best = s
		bestInfo = ps.Info
		bestRelease = core.TrickplayCacheKey(ps)
	}
	if best == nil {
		return "", core.MediaInfo{}, 0, 0, false
	}
	interval, width := trickplayShape(b.deps.Trickplay)
	if req != nil && previewDemandEnabled(b.deps.Trickplay) && req.Start < bestInfo.Duration {
		b.ensureTrickplay(ctx, best, 0, *req)
	}
	return bestRelease, bestInfo, interval, width, true
}

func (b *Broker) sessionTrickplayReady(ctx context.Context, a frontend.SessionAccess, sessionID string, req *core.TrickplayRequest) (string, core.MediaInfo, time.Duration, int, error) {
	if b == nil || b.deps.Trickplay == nil || sessionID == "" || b.deps.Playback == nil {
		return "", core.MediaInfo{}, 0, 0, core.ErrNotFound
	}
	if a.Owner || a.Viewer == nil || a.Protocol == "" || a.Device.ID == "" {
		return "", core.MediaInfo{}, 0, 0, core.ErrUnauthorized
	}
	viewer, err := b.viewer(ctx, a.Viewer)
	if err != nil {
		return "", core.MediaInfo{}, 0, 0, err
	}
	b.mu.Lock()
	closed := b.closed
	cur := b.sessions[sessionID]
	var s brokerSession
	if cur != nil {
		s = *cur
	}
	b.mu.Unlock()
	if closed || cur == nil || s.live || s.grant == "" || s.playID == "" || s.public.ViewerID != viewer.ID || s.public.Protocol != a.Protocol || s.public.Device.ID != a.Device.ID {
		return "", core.MediaInfo{}, 0, 0, core.ErrNotFound
	}
	confirmed, err := b.confirmCurrent(ctx, viewer, s.caps)
	if err != nil {
		return "", core.MediaInfo{}, 0, 0, err
	}
	if confirmed == nil || confirmed.ID != s.public.ViewerID {
		return "", core.MediaInfo{}, 0, 0, core.ErrUnauthorized
	}
	if !b.currentItemPolicy(ctx, confirmed, &s) {
		return "", core.MediaInfo{}, 0, 0, frontend.ErrForbidden
	}
	if !b.neutralCurrent(ctx, &s) {
		return "", core.MediaInfo{}, 0, 0, core.ErrNotFound
	}
	ps, ok := b.deps.Playback.Session(s.playID)
	if !ok || ps == nil || ps.Resolution == nil || ps.Resolution.Release.ID == "" || (len(ps.Info.Streams) > 0 && ps.Info.Video() == nil) || !b.trickplayBindingCurrent(&s, ps) {
		return "", core.MediaInfo{}, 0, 0, core.ErrNotFound
	}
	release := core.TrickplayCacheKey(ps)
	if release == "" {
		return "", core.MediaInfo{}, 0, 0, core.ErrNotFound
	}
	interval, width := trickplayShape(b.deps.Trickplay)
	if req != nil && previewDemandEnabled(b.deps.Trickplay) && req.Start < ps.Info.Duration {
		b.ensureTrickplay(ctx, &s, 0, *req)
	}
	return release, ps.Info, interval, width, nil
}

func trickplayOfferFromSample(sample []byte, providerWidth, count int, interval, coverage time.Duration, revision uint64, generating bool) (frontend.TrickplayOffer, bool) {
	if len(sample) == 0 || count < 1 || interval <= 0 {
		return frontend.TrickplayOffer{}, false
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(sample))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > trickplayMaxEdge || cfg.Height > trickplayMaxEdge {
		return frontend.TrickplayOffer{}, false
	}
	width := providerWidth
	if width <= 0 || width > trickplayMaxEdge {
		width = cfg.Width
	}
	bandwidth := int(float64(len(sample)*8) / interval.Seconds())
	if coverage < 0 {
		coverage = 0
	}
	return frontend.TrickplayOffer{
		Width:         width,
		Height:        cfg.Height,
		Columns:       trickplayColumns,
		Rows:          trickplayRows,
		Count:         count,
		Interval:      interval,
		Bandwidth:     bandwidth,
		CoverageUntil: coverage,
		Revision:      revision,
		Generating:    generating,
	}, true
}

func previewDemandEnabled(p core.TrickplayProvider) bool {
	demand, ok := p.(core.TrickplayDemand)
	return ok && demand.TrickplayEnabled()
}

func (b *Broker) trickplayFailed(release string, request *core.TrickplayRequest) bool {
	failures, ok := b.deps.Trickplay.(core.TrickplayFailures)
	return ok && failures.TrickplayFailed(release, request)
}

func (b *Broker) buildTrickplayOffer(release string, info core.MediaInfo, interval time.Duration, providerWidth int) (frontend.TrickplayOffer, bool) {
	count := thumbnailCount(info.Duration, interval)
	if count < 1 {
		return frontend.TrickplayOffer{}, false
	}
	if ins, ok := b.deps.Trickplay.(core.TrickplayInspector); ok {
		state, ok := ins.TrickplayState(release, info.Duration)
		if !ok {
			if b.trickplayFailed(release, nil) {
				offer, _ := frontend.DescribeTrickplay(info.Duration, interval, providerWidth)
				offer.Failed = true
				return offer, false
			}
			if previewDemandEnabled(b.deps.Trickplay) {
				return frontend.DescribeTrickplay(info.Duration, interval, providerWidth)
			}
			return frontend.TrickplayOffer{}, false
		}
		return trickplayOfferFromSample(state.SampleJPEG, providerWidth, count, interval, state.CoverageUntil, state.Revision, state.Generating)
	}
	frame, ok := b.deps.Trickplay.TrickplayFrame(release, 0)
	if !ok || len(frame) == 0 {
		return frontend.TrickplayOffer{}, false
	}
	return trickplayOfferFromSample(frame, providerWidth, count, interval, info.Duration, 1, false)
}

func renderTrickplaySheet(offer frontend.TrickplayOffer, cells [][]byte) ([]byte, error) {
	canvas := image.NewRGBA(image.Rect(0, 0, offer.Width*offer.Columns, offer.Height*offer.Rows))
	drawn := false
	decoded := make(map[*byte]image.Image)
	for cell, raw := range cells {
		if len(raw) == 0 {
			continue
		}
		img, seen := decoded[&raw[0]]
		if !seen {
			cfg, err := jpeg.DecodeConfig(bytes.NewReader(raw))
			if err == nil && kitimages.WithinRasterBudget(cfg) {
				img, _ = jpeg.Decode(bytes.NewReader(raw))
			}
			decoded[&raw[0]] = img
		}
		if img == nil {
			continue
		}
		col, row := cell%offer.Columns, cell/offer.Columns
		draw.Draw(canvas, image.Rect(col*offer.Width, row*offer.Height, (col+1)*offer.Width, (row+1)*offer.Height), img, img.Bounds().Min, draw.Src)
		drawn = true
	}
	if !drawn {
		return nil, core.ErrNotFound
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, canvas, &jpeg.Options{Quality: 80}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (b *Broker) composeTrickplaySheet(release string, info core.MediaInfo, interval time.Duration, providerWidth, requestedWidth, index int, unchanged func(frontend.TrickplayOffer) bool) (frontend.TrickplaySheetResult, error) {
	count := thumbnailCount(info.Duration, interval)
	per := trickplayColumns * trickplayRows
	if count < 1 || index < 0 || per <= 0 {
		return frontend.TrickplaySheetResult{}, core.ErrNotFound
	}
	sheets := (count + per - 1) / per
	if index >= sheets {
		return frontend.TrickplaySheetResult{}, core.ErrNotFound
	}
	startSlot := index * per
	slotCount := min(per, count-startSlot)
	if ins, ok := b.deps.Trickplay.(core.TrickplayInspector); ok {
		snap, ok := ins.TrickplaySheetSnapshot(release, info.Duration, startSlot, slotCount)
		if !ok || !snap.Drawn {
			request := core.TrickplayRequest{Start: time.Duration(startSlot) * interval, Slots: slotCount}
			if previewDemandEnabled(b.deps.Trickplay) && !b.trickplayFailed(release, &request) && (requestedWidth == 0 || requestedWidth == providerWidth) {
				return frontend.TrickplaySheetResult{}, core.ErrNotAvailable
			}
			return frontend.TrickplaySheetResult{}, core.ErrNotFound
		}
		offer, ok := trickplayOfferFromSample(snap.State.SampleJPEG, providerWidth, count, interval, snap.State.CoverageUntil, snap.State.Revision, snap.State.Generating)
		if !ok || (requestedWidth > 0 && offer.Width != requestedWidth) {
			return frontend.TrickplaySheetResult{}, core.ErrNotFound
		}
		if unchanged != nil && unchanged(offer) {
			return frontend.TrickplaySheetResult{Offer: offer, Fallback: snap.Fallback, NotModified: true}, nil
		}
		body, err := renderTrickplaySheet(offer, snap.Cells)
		if err != nil {
			return frontend.TrickplaySheetResult{}, err
		}
		return frontend.TrickplaySheetResult{Body: body, Offer: offer, Fallback: snap.Fallback}, nil
	}
	offer, ok := b.buildTrickplayOffer(release, info, interval, providerWidth)
	if !ok || (requestedWidth > 0 && offer.Width != requestedWidth) {
		return frontend.TrickplaySheetResult{}, core.ErrNotFound
	}
	cells := make([][]byte, slotCount)
	drawn, fallback := false, false
	for cell := 0; cell < slotCount; cell++ {
		frame, ok := b.deps.Trickplay.TrickplayFrame(release, time.Duration(startSlot+cell)*interval)
		if !ok || len(frame) == 0 {
			fallback = true
			continue
		}
		cells[cell] = frame
		drawn = true
	}
	if !drawn {
		return frontend.TrickplaySheetResult{}, core.ErrNotFound
	}
	if unchanged != nil && unchanged(offer) {
		return frontend.TrickplaySheetResult{Offer: offer, Fallback: fallback, NotModified: true}, nil
	}
	body, err := renderTrickplaySheet(offer, cells)
	if err != nil {
		return frontend.TrickplaySheetResult{}, err
	}
	return frontend.TrickplaySheetResult{Body: body, Offer: offer, Fallback: fallback}, nil
}

func (b *Broker) sheetTrickplayRequest(width, index int) *core.TrickplayRequest {
	if b == nil || !previewDemandEnabled(b.deps.Trickplay) || index < 0 || index >= 100000 {
		return nil
	}
	interval, expectedWidth := trickplayShape(b.deps.Trickplay)
	if width != 0 && width != expectedWidth {
		return nil
	}
	const slots = trickplayColumns * trickplayRows
	return &core.TrickplayRequest{Start: time.Duration(index*slots) * interval, Slots: slots}
}

// SessionTrickplayOffer returns trickplay metadata bound strictly to sessionID
// without starting generation.
func (b *Broker) SessionTrickplayOffer(ctx context.Context, a frontend.SessionAccess, sessionID string) (frontend.TrickplayOffer, error) {
	release, info, interval, width, err := b.sessionTrickplayReady(ctx, a, sessionID, nil)
	if err != nil {
		return frontend.TrickplayOffer{}, err
	}
	offer, ok := b.buildTrickplayOffer(release, info, interval, width)
	if !ok {
		return frontend.TrickplayOffer{}, core.ErrNotFound
	}
	return offer, nil
}

// SessionTrickplaySheet composes or revalidates one JPEG sheet bound strictly
// to sessionID and requests just that sheet’s preview window.
func (b *Broker) SessionTrickplaySheet(ctx context.Context, a frontend.SessionAccess, sessionID string, width, index int, unchanged func(frontend.TrickplayOffer) bool) (frontend.TrickplaySheetResult, error) {
	release, info, interval, providerWidth, err := b.sessionTrickplayReady(ctx, a, sessionID, b.sheetTrickplayRequest(width, index))
	if err != nil {
		return frontend.TrickplaySheetResult{}, err
	}
	return b.composeTrickplaySheet(release, info, interval, providerWidth, width, index, unchanged)
}

// TrickplayOffer revalidates the viewer, item, version, and source generation
// before advertising tiles. A false offer leaves the Jellyfin map empty.
func (b *Broker) TrickplayOffer(ctx context.Context, a frontend.SessionAccess, item core.RatingKey) (frontend.TrickplayOffer, bool) {
	release, info, interval, width, ok := b.trickplayReady(ctx, a, item, nil)
	if !ok {
		return frontend.TrickplayOffer{}, false
	}
	offer, ok := b.buildTrickplayOffer(release, info, interval, width)
	if a.Protocol == "jellyfin" && strings.EqualFold(a.Device.Client, "Findroid") {
		offer = frontend.FindroidSheetOffer(offer)
	}
	return offer, ok
}

// TrickplaySheet composes one JPEG grid from the borrowed provider's frames.
func (b *Broker) TrickplaySheet(ctx context.Context, a frontend.SessionAccess, item core.RatingKey, index int) ([]byte, error) {
	request := b.sheetTrickplayRequest(0, index)
	findroid := a.Protocol == "jellyfin" && strings.EqualFold(a.Device.Client, "Findroid")
	if findroid && request != nil {
		grid := frontend.FindroidSheetOffer(frontend.TrickplayOffer{})
		request.Slots = grid.Columns * grid.Rows
		interval, _ := trickplayShape(b.deps.Trickplay)
		request.Start = time.Duration(index*request.Slots) * interval
		request.EarlyFrame = true
	}
	release, info, interval, width, ok := b.trickplayReady(ctx, a, item, request)
	if !ok {
		return nil, core.ErrNotFound
	}
	if findroid {
		if ins, ok := b.deps.Trickplay.(core.TrickplayInspector); ok {
			return b.findroidSheet(ctx, a, item, release, info, index, interval, width, request, ins)
		}
	}
	res, err := b.composeTrickplaySheet(release, info, interval, width, 0, index, nil)
	if err != nil {
		return nil, err
	}
	return res.Body, nil
}

// Findroid 1.2 fetches sheets in order and publishes its bitmap list only
// after the last request. A missing sheet shifts the rest of that list.
func (b *Broker) findroidSheet(ctx context.Context, a frontend.SessionAccess, item core.RatingKey, release string, info core.MediaInfo, index int, interval time.Duration, width int, request *core.TrickplayRequest, ins core.TrickplayInspector) ([]byte, error) {
	count := thumbnailCount(info.Duration, interval)
	offer := frontend.FindroidSheetOffer(frontend.TrickplayOffer{Width: width})
	per := offer.Columns * offer.Rows
	start := index * per
	if start >= count {
		return nil, core.ErrNotFound
	}
	slots := min(per, count-start)
	snapshot, ok := waitForFindroidSheet(ctx, ins, release, info.Duration, start, slots)
	if (!ok || !snapshot.Drawn) && !snapshot.State.Generating && ctx.Err() == nil {
		// Findroid prefetches each bitmap once. Retry a completed empty
		// extraction here before asking the client to retry the HTTP request.
		current, _, _, _, currentOK := b.trickplayReady(ctx, a, item, request)
		if !currentOK || current != release {
			return nil, core.ErrNotFound
		}
		snapshot, ok = waitForFindroidSheet(ctx, ins, release, info.Duration, start, slots)
	}
	current, _, _, _, currentOK := b.trickplayReady(ctx, a, item, nil)
	if !currentOK || current != release {
		return nil, core.ErrNotFound
	}
	if !ok || !snapshot.Drawn {
		return nil, core.ErrNotAvailable
	}
	// Findroid uses the geometry advertised before playback when it crops
	// each bitmap, including every padding cell on the last sheet.
	cells := make([][]byte, per)
	for i := range cells {
		var closest []byte
		distance := len(cells)
		for j, cell := range snapshot.Cells {
			if d := max(i-j, j-i); len(cell) > 0 && d < distance {
				closest, distance = cell, d
			}
		}
		if len(closest) == 0 {
			closest = snapshot.State.SampleJPEG
		}
		cells[i] = closest
	}
	return renderTrickplaySheet(offer, cells)
}

func waitForFindroidSheet(ctx context.Context, ins core.TrickplayInspector, release string, duration time.Duration, start, slots int) (core.TrickplaySheetSnapshot, bool) {
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		snapshot, ok := ins.TrickplaySheetSnapshot(release, duration, start, slots)
		if !snapshot.State.Generating || ok && !snapshot.Fallback {
			return snapshot, ok
		}
		select {
		case <-ctx.Done():
			return ins.TrickplaySheetSnapshot(release, duration, start, slots)
		case <-tick.C:
		}
	}
}

// TrickplayAvailable reports whether the borrowed provider has previews for id.
func (b *Broker) TrickplayAvailable(id string) bool {
	if b == nil || b.deps.Trickplay == nil || id == "" {
		return false
	}
	return b.deps.Trickplay.TrickplayAvailable(id)
}

// TrickplayBIF returns the sparse BIF snapshot for id from the borrowed provider.
func (b *Broker) TrickplayBIF(id string) ([]byte, bool) {
	if b == nil || b.deps.Trickplay == nil || id == "" {
		return nil, false
	}
	return b.deps.Trickplay.TrickplayBIF(id)
}

// TrickplayFrame returns a single generated JPEG frame for id at offset at.
func (b *Broker) TrickplayFrame(id string, at time.Duration) ([]byte, bool) {
	if b == nil || b.deps.Trickplay == nil || id == "" {
		return nil, false
	}
	return b.deps.Trickplay.TrickplayFrame(id, at)
}

// CancelTrickplay cancels idle preview generation for id when supported.
func (b *Broker) CancelTrickplay(id string) {
	if b == nil || b.deps.Trickplay == nil || id == "" {
		return
	}
	if canceler, ok := b.deps.Trickplay.(frontend.TrickplayCanceler); ok {
		canceler.CancelTrickplay(id)
	}
}

// SourceTrickplay advertises or requests previews for an already
// authorized source. Plex owns the part-to-source authorization.
func (b *Broker) SourceTrickplay(ctx context.Context, ps *core.PlaySession, request bool, frame *time.Duration) bool {
	if b == nil || b.deps.Playback == nil || !previewDemandEnabled(b.deps.Trickplay) {
		return false
	}
	if ps == nil {
		return !request // Metadata can advertise before the source has opened.
	}
	if ps.Info.Duration <= 0 || ps.Info.Duration > frontend.TrickplayMaxDuration || (len(ps.Info.Streams) > 0 && ps.Info.Video() == nil) {
		return false
	}
	key := core.TrickplayCacheKey(ps)
	if key == "" || b.trickplayFailed(key, nil) {
		return false
	}
	if !request {
		return true
	}
	input := b.deps.Playback.InputURL(ps.ID)
	if input == "" || frame != nil && (*frame < 0 || *frame >= ps.Info.Duration) {
		return false
	}
	req := core.TrickplayRequest{Coarse: frame == nil}
	if frame != nil {
		interval, _ := trickplayShape(b.deps.Trickplay)
		if *frame%core.TrickplayCoarseInterval == 0 {
			req.Start, req.Slots = *frame, 1
		} else {
			req.Start, req.Slots = max(0, *frame-interval), 3
		}
	}
	demand := b.deps.Trickplay.(core.TrickplayDemand)
	demand.RequestTrickplay(ctx, core.TrickplaySource{
		ReleaseID: key, InputURL: input, Info: ps.Info, Request: &req,
		Current: func() bool {
			current, ok := b.deps.Playback.Session(ps.ID)
			return ok && core.TrickplayCacheKey(current) == key && b.deps.Playback.InputURL(ps.ID) == input
		},
	})
	return !b.trickplayFailed(key, &req)
}

func (b *Broker) ItemTrickplayBIF(ctx context.Context, a frontend.SessionAccess, item core.RatingKey) ([]byte, error) {
	req := core.TrickplayRequest{Coarse: true}
	if b == nil || !previewDemandEnabled(b.deps.Trickplay) {
		return nil, core.ErrNotFound
	}
	key, _, _, _, ok := b.trickplayReady(ctx, a, item, &req)
	if !ok {
		return nil, core.ErrNotFound
	}
	if data, ok := b.deps.Trickplay.TrickplayBIF(key); ok {
		return data, nil
	}
	if b.trickplayFailed(key, &req) {
		return nil, core.ErrNotFound
	}
	return nil, core.ErrNotAvailable
}

func (b *Broker) ItemTrickplayFrame(ctx context.Context, a frontend.SessionAccess, item core.RatingKey, at time.Duration) ([]byte, error) {
	if b == nil || !previewDemandEnabled(b.deps.Trickplay) {
		return nil, core.ErrNotFound
	}
	req := core.TrickplayRequest{Start: at, Slots: 1}
	key, info, _, _, ok := b.trickplayReady(ctx, a, item, &req)
	if !ok || at < 0 || at >= info.Duration {
		return nil, core.ErrNotFound
	}
	if frame, ok := b.deps.Trickplay.TrickplayFrame(key, at); ok {
		return frame, nil
	}
	if b.trickplayFailed(key, &req) {
		return nil, core.ErrNotFound
	}
	return nil, core.ErrNotAvailable
}
