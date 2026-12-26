package livetv

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/markers"
)

// breakLoop keeps the act breaks that an episode showed while it aired. It opens no
// source and looks at nothing between airings.
func (s *Service) breakLoop() {
	defer s.wg.Done()
	for {
		select {
		case <-s.serviceContext().Done():
			return
		case observation := <-s.breakObserved:
			s.storeBreakObservation(observation)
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

// breakPointsAfter is how far ahead learned breaks take effect: beyond every guide
// (frontend.MaxLiveGuideSpan). Breaks inside an episode make its slot longer and move
// what follows, and nothing that somebody has seen in a guide may move.
const breakPointsAfter = frontend.MaxLiveGuideSpan + 24*time.Hour

// publishBreaks saves an episode's breaks in every channel that airs it, where they stay
// for its next airing, whenever and on whichever server that is. An episode that has
// breaks already and airs within breakPointsAfter keeps those; its next airing merges
// what was learned meanwhile. The channel is updated with compare-and-swap, so an
// owner's save always wins.
func (s *Service) publishBreaks(key core.RatingKey, points []markers.BreakPoint, duration int64, releaseID, revision string) {
	cs, err := s.virtualChannels(s.serviceContext())
	if err != nil {
		return
	}
	changed := false
	for _, c := range cs {
		if !channelHasNaturalBreakPolicy(c) {
			continue
		}
		for range 3 {
			saved, again := s.saveBreaks(c, key, points, duration, releaseID, revision)
			changed = changed || saved
			if !again {
				break
			}
		}
	}
	if changed {
		_ = s.refreshVirtualGuideIfWarm(s.serviceContext())
	}
}

// saveBreaks does that for one channel. again reports that somebody else saved it first.
func (s *Service) saveBreaks(listed Channel, key core.RatingKey, points []markers.BreakPoint, duration int64, releaseID, revision string) (saved, again bool) {
	ctx := s.serviceContext()
	var raw string
	if s.o.DB.QueryRowContext(ctx, `SELECT data FROM livetv_channels WHERE id=?`, listed.ID).Scan(&raw) != nil {
		return false, false
	}
	// Decode into a fresh value: listed can be a published guide snapshot's
	// channel, whose Items and Look are shared with concurrent readers.
	var c Channel
	if json.Unmarshal([]byte(raw), &c) != nil {
		return false, false
	}
	// Traverse materialized source snapshots too (including nested mixes,
	// pins and block overrides), without discarding additive JSON fields.
	var document any
	if json.Unmarshal([]byte(raw), &document) != nil {
		return false, false
	}
	now := s.o.Now()
	planned, known := false, false
	soon := func() bool {
		if !planned {
			planned = true
			c.lengths = s.knownChannelLengths(c.ID)
			// The preceding content slice belongs to it, too: during a break inside a
			// programme what is on air has no key.
			for _, airing := range Schedule(s.graphicsChannel(c), now.Add(-time.Duration(duration)*time.Millisecond-time.Hour), now.Add(breakPointsAfter)) {
				if known = airing.Item.Key == key; known {
					break
				}
			}
		}
		return known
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
		if len(selected) == 0 {
			return
		}
		offsets := make([]int64, 0, len(selected))
		for _, point := range selected {
			offsets = append(offsets, point.AtMS)
		}
		oldJSON, _ := json.Marshal(v["breakPoints"])
		var old []markers.BreakPoint
		_ = json.Unmarshal(oldJSON, &old)
		if slices.Equal(old, selected) && v["breakReleaseId"] == releaseID && v["breakRevision"] == revision {
			return
		}
		if len(old) > 0 && soon() {
			return
		}
		v["breakAvailableAfterMs"] = now.Add(breakPointsAfter).UnixMilli()
		v["breakPoints"] = selected
		v["breakPointsMs"] = offsets
		v["breakReleaseId"] = releaseID
		v["breakRevision"] = revision
		saved = true
	})
	if !saved {
		return false, false
	}
	b, err := json.Marshal(document)
	if err != nil {
		return false, false
	}
	tx, err := s.o.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, false
	}
	defer tx.Rollback()
	if err := s.lockChannelWriter(ctx, tx); err != nil {
		return false, false
	}
	result, err := tx.ExecContext(ctx, `UPDATE livetv_channels SET data=? WHERE id=? AND CAST(data AS TEXT)=?`, string(b), listed.ID, raw)
	if err != nil {
		return false, false
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return false, err == nil
	}
	return tx.Commit() == nil, false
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
