package livetv

import (
	"encoding/json"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/markers"
)

func (s *Service) wakeBreakLoop() {
	if s.breakWake != nil {
		select {
		case s.breakWake <- struct{}{}:
		default:
		}
	}
}

func (s *Service) breakLoopActive(now time.Time) bool {
	return s.virtualGuideActive(now) || len(s.recentlyWatched()) > 0
}

// breakLoop keeps the act breaks that an episode showed while it aired, and saves them
// with the channels that will air it again. It opens no source. The programming is
// updated with compare-and-swap so a concurrent owner save always wins.
func (s *Service) breakLoop() {
	defer s.wg.Done()
	timer := s.newTimer(time.Minute)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	defer timer.Stop()
	for {
		if !s.breakLoopActive(s.o.Now()) {
			select {
			case <-s.serviceContext().Done():
				return
			case observation := <-s.breakObserved:
				s.storeBreakObservation(observation)
				continue
			case <-s.breakWake:
				continue
			}
		}
		s.publishObservedBreaks()
		timer.Reset(time.Minute)
		select {
		case <-s.serviceContext().Done():
			return
		case observation := <-s.breakObserved:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			s.storeBreakObservation(observation)
		case <-s.breakWake:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		case <-timer.C:
		}
	}
}

func channelHasNaturalBreakPolicy(c Channel) bool {
	if naturalBreakPolicy(c.Look) {
		return true
	}
	for _, b := range c.Blocks {
		if naturalBreakPolicy(b.Breaks) {
			return true
		}
	}
	for _, p := range c.Pins {
		if naturalBreakPolicy(p.Breaks) {
			return true
		}
	}
	return false
}

// publishObservedBreaks saves what was seen for the episodes that air within two hours.
// The observations stay, bounded, until all channels can publish them safely.
func (s *Service) publishObservedBreaks() {
	if len(s.observedBreaks) == 0 {
		return
	}
	cs, err := s.virtualChannels(s.serviceContext())
	if err != nil {
		return
	}
	now := s.o.Now()
	done := map[core.RatingKey]bool{}
	for _, c := range cs {
		if !c.Enabled || !channelHasNaturalBreakPolicy(c) {
			continue
		}
		eligible := s.channelNaturalBreakKeys(c)
		if len(eligible) == 0 {
			continue
		}
		c.lengths = s.knownChannelLengths(c.ID)
		for _, p := range Schedule(c, now, now.Add(2*time.Hour)) {
			if done[p.Item.Key] || !eligible[p.Item.Key] || !p.Start.After(now.Add(time.Minute)) {
				continue
			}
			if observed, ok := s.observedBreaks[p.Item.Key]; ok {
				done[p.Item.Key] = true
				s.publishBreaks(p.Item.Key, observed.points, observed.input.Info.Duration.Milliseconds(), observed.input.ReleaseID, observed.input.Revision)
			}
		}
	}
}

func (s *Service) publishBreaks(key core.RatingKey, points []markers.BreakPoint, duration int64, releaseID, revision string) {
	cs, err := s.virtualChannels(s.serviceContext())
	if err != nil {
		return
	}
	for _, listed := range cs {
		if !channelHasNaturalBreakPolicy(listed) {
			continue
		}
		var raw string
		if s.o.DB.QueryRowContext(s.serviceContext(), `SELECT data FROM livetv_channels WHERE id=?`, listed.ID).Scan(&raw) != nil {
			continue
		}
		// Decode into a fresh value: listed can be a published guide snapshot's
		// channel, whose Items and Look are shared with concurrent readers.
		var c Channel
		if json.Unmarshal([]byte(raw), &c) != nil {
			continue
		}
		// Traverse materialized source snapshots too (including nested mixes,
		// pins and block overrides), without discarding additive JSON fields.
		var document any
		if json.Unmarshal([]byte(raw), &document) != nil {
			continue
		}
		changed := false
		activeKnown := false
		// Include the preceding content slice: an in-programme commercial pod
		// has key zero but still belongs to the existing act timeline.
		for _, airing := range Schedule(s.graphicsChannel(c), s.o.Now().Add(-time.Duration(duration)*time.Millisecond-time.Hour), s.o.Now().Add(time.Millisecond)) {
			if airing.Item.Key != 0 {
				activeKnown = airing.Item.Key == key && len(airing.Item.BreakPointsMS) > 0
			}
		}
		walkNaturalBreakItems(document, c.Look, func(v map[string]any, policy *ChannelLook) {
			id, ok := v["key"].(float64)
			if !ok || core.RatingKey(id) != key {
				return
			}
			d, _ := v["durationMs"].(float64)
			if d <= 0 {
				return
			}
			usable := min(duration, int64(d))
			k := max(1, int((usable+1799999)/1800000)) * policy.BreakPattern.PodsPerHalfHour
			selected := markers.SelectBreaks(points, usable, k, max(int64(180000), usable/int64(k+1)/2))
			offsets := make([]int64, 0, len(selected))
			for _, point := range selected {
				offsets = append(offsets, point.AtMS)
			}
			oldJSON, _ := json.Marshal(v["breakPoints"])
			newJSON, _ := json.Marshal(selected)
			if string(oldJSON) == string(newJSON) && v["breakReleaseId"] == releaseID && v["breakRevision"] == revision {
				return
			}
			if activeKnown {
				return
			}
			v["breakAvailableAfterMs"] = s.o.Now().Add(time.Minute).UnixMilli()
			v["breakPoints"] = selected
			v["breakPointsMs"] = offsets
			v["breakReleaseId"] = releaseID
			v["breakRevision"] = revision
			changed = true
		})
		if !changed {
			continue
		}
		b, e := json.Marshal(document)
		if e != nil || string(b) == raw {
			continue
		}
		ctx := s.serviceContext()
		tx, e := s.o.DB.BeginTx(ctx, nil)
		if e != nil {
			continue
		}
		if e := s.lockChannelWriter(ctx, tx); e != nil {
			_ = tx.Rollback()
			continue
		}
		result, e := tx.ExecContext(ctx, `UPDATE livetv_channels SET data=? WHERE id=? AND CAST(data AS TEXT)=?`, string(b), listed.ID, raw)
		if e != nil {
			_ = tx.Rollback()
			continue
		}
		n, _ := result.RowsAffected()
		if e := tx.Commit(); e != nil {
			continue
		}
		if n > 0 {
			_ = s.refreshVirtualGuideIfWarm(ctx)
			s.invalidate(listed.ID, "")
			s.bumpLineup()
		}
	}
}

func naturalBreakPolicy(p *ChannelLook) bool {
	return p != nil && p.BreakPattern != nil && p.BreakPattern.Inside && (p.BreakPlacement == "" || p.BreakPlacement == "natural")
}

// A non-null block/pin breaks object replaces the entire break policy.
func walkNaturalBreakItems(node any, policy *ChannelLook, visit func(map[string]any, *ChannelLook)) {
	switch v := node.(type) {
	case []any:
		for _, child := range v {
			walkNaturalBreakItems(child, policy, visit)
		}
	case map[string]any:
		if override, ok := v["breaks"].(map[string]any); ok {
			b, _ := json.Marshal(override)
			var p ChannelLook
			if json.Unmarshal(b, &p) == nil {
				policy = &p
			}
		}
		if _, ok := v["durationMs"]; ok && naturalBreakPolicy(policy) {
			visit(v, policy)
			return
		}
		for _, child := range v {
			walkNaturalBreakItems(child, policy, visit)
		}
	}
}
func (s *Service) channelNaturalBreakKeys(c Channel) map[core.RatingKey]bool {
	keys := map[core.RatingKey]bool{}
	var raw string
	if s.o.DB.QueryRowContext(s.serviceContext(), `SELECT data FROM livetv_channels WHERE id=?`, c.ID).Scan(&raw) != nil {
		return keys
	}
	var doc any
	if json.Unmarshal([]byte(raw), &doc) != nil {
		return keys
	}
	walkNaturalBreakItems(doc, c.Look, func(item map[string]any, _ *ChannelLook) {
		if key, ok := item["key"].(float64); ok {
			keys[core.RatingKey(key)] = true
		}
	})
	return keys
}
