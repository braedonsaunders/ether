package livetv

import (
	"context"
	"maps"
	"slices"
	"time"
)

// A channel is marked while every input it could play is dead: it failed, and
// failed again some time later, with nothing working in between. The mark says
// whether that has gone on for a day. It only informs: a marked channel is listed
// and can be played as before, and one successful open of any input clears it.
const (
	failingRecently = "recently"
	failingForADay  = "for_a_day"

	deadApart = 10 * time.Minute // between the two failures that make an input dead
	deadLong  = 24 * time.Hour
	// watchedFor is how long a try keeps a channel among those Ether checks, and
	// how long a failure nobody has seen repeated still counts.
	watchedFor = 7 * 24 * time.Hour
)

type failingMark struct{ signature, value string }

// noteAnswer records what an open of this input said, for the marks. A refusal
// of the login, a full line or a request limit says nothing about the channel.
func (h *SourceHistory) noteAnswer(now time.Time, failure string) {
	switch failure {
	case "":
		h.Answered, h.DownSince, h.DownAt = now, time.Time{}, time.Time{}
	case "auth", "refused", "rate_limited":
	default:
		// A single failure a day old pairs with nothing: two glitches days
		// apart are no outage.
		lone := h.DownAt.Sub(h.DownSince) < deadApart && now.Sub(h.DownAt) > deadLong
		if h.DownSince.IsZero() || lone || now.Sub(h.DownAt) > watchedFor {
			h.DownSince = now
		}
		h.DownAt = now
	}
}

// noteChecked records what a check heard of an input: the facts its mark is made
// of and nothing else. Which input a viewer gets follows plays alone.
func (s *Service) noteChecked(channelID string, src StreamSource, err error) {
	failure, since := "", time.Time{}
	if err != nil {
		var silent bool
		if silent, since = s.slotNow(channelID); silent {
			return
		}
		failure = historyErrorClass(err)
	}
	now := s.clockNow()
	s.history.update(channelID, src, func(h *SourceHistory) {
		h.forgetBefore(since)
		h.noteAnswer(now, failure)
	})
	s.noteChannelFailing(channelID, err)
}

// silentSlot reports an event slot with nothing on. Silence is what it should
// send: it is neither checked nor marked, and a failure then counts for nothing.
func (s *Service) silentSlot(c Channel, now time.Time) bool {
	if e := s.slotEvent(c); e != nil {
		return e.Empty || now.Before(e.Start) || !now.Before(e.End)
	}
	return readChannelLabel(c.sourceName(), time.Time{}, nil).Empty
}

func (s *Service) slotEvent(c Channel) *ChannelEvent {
	t := c.Tidy
	if l := s.tidyIndex.Load(); l != nil {
		t = l.byID[c.ID]
	}
	if t == nil {
		return nil
	}
	return t.Event
}

// slotNow reads a channel's event slot for a failure that has just happened:
// whether it counts, and when the event it belongs to began.
func (s *Service) slotNow(channelID string) (silent bool, since time.Time) {
	c, ok := s.cachedChannelByID(channelID)
	if !ok {
		return false, time.Time{}
	}
	if e := s.slotEvent(c); e != nil {
		since = e.Start
	}
	return s.silentSlot(c, s.clockNow()), since
}

// forgetBefore drops the failures of an event that is over.
func (h *SourceHistory) forgetBefore(start time.Time) {
	if h.DownSince.Before(start) {
		h.DownSince, h.DownAt = time.Time{}, time.Time{}
	}
}

func (h SourceHistory) dead(now time.Time) bool {
	return !h.DownSince.IsZero() && h.DownAt.Sub(h.DownSince) >= deadApart && now.Sub(h.DownAt) <= watchedFor
}

// failingFor reads the histories of a channel's inputs: the value of its mark, or "".
func (s *Service) failingFor(c Channel, now time.Time) string {
	if c.Kind != "iptv" || s.silentSlot(c, now) || normalizeStreamSources(&c) != nil {
		return ""
	}
	var since time.Time
	if e := s.slotEvent(c); e != nil {
		since = e.Start
	}
	mark := ""
	for _, src := range c.StreamSources {
		if !src.Enabled || !s.autoDonorActive(src.AutoFrom) {
			continue
		}
		h, ok := s.sourceHistory(c.ID, src)
		if !ok || !h.dead(now) || h.DownSince.Before(since) {
			return ""
		}
		if h.DownAt.Sub(h.DownSince) < deadLong {
			mark = failingRecently
		} else if mark == "" {
			mark = failingForADay
		}
	}
	return mark
}

// channelFailing is the mark of a channel, for every list of channels.
func (s *Service) channelFailing(c Channel) string {
	s.healthMu.RLock()
	mark, ok := s.failing[c.ID]
	s.healthMu.RUnlock()
	if ok && mark.signature == inputsSignature(c) {
		return mark.value
	}
	return ""
}

// setFailing brings the mark of a channel up to date.
func (s *Service) setFailing(c Channel) {
	mark := failingMark{inputsSignature(c), s.failingFor(c, s.clockNow())}
	s.healthMu.Lock()
	old := s.failing[c.ID]
	if mark.value == "" {
		delete(s.failing, c.ID)
	} else {
		if s.failing == nil {
			s.failing = map[string]failingMark{}
		}
		s.failing[c.ID] = mark
	}
	s.healthMu.Unlock()
	if old.value != mark.value {
		s.bumpHealthRevision()
		s.bumpLineup()
	}
}

// noteChannelFailing follows an open of one of the channel's inputs.
func (s *Service) noteChannelFailing(channelID string, err error) {
	if err != nil {
		if c, ok := s.cachedChannelByID(channelID); ok {
			s.setFailing(c)
		}
		return
	}
	// One input that answers ends the mark, whether or not the channel is at hand.
	s.healthMu.Lock()
	_, marked := s.failing[channelID]
	delete(s.failing, channelID)
	s.healthMu.Unlock()
	if marked {
		s.bumpHealthRevision()
		s.bumpLineup()
	}
}

// refreshMarks reads the marks again from what is stored: after a start, when
// another server has written, and as a failure grows too old to count.
func (s *Service) refreshMarks(ctx context.Context) {
	ids := map[string]bool{}
	s.history.entries.Range(func(_, v any) bool {
		if h := v.(*SourceHistory); !h.DownSince.IsZero() {
			ids[h.ChannelID] = true
		}
		return true
	})
	s.healthMu.RLock()
	for id := range s.failing {
		ids[id] = true
	}
	s.healthMu.RUnlock()
	if len(ids) == 0 {
		return
	}
	if _, err := s.channelSummaries(ctx); err != nil { // reads the event labels
		return
	}
	channels, err := s.channelsByIDs(ctx, slices.Collect(maps.Keys(ids)))
	if err != nil {
		return
	}
	for id := range ids {
		c, ok := channels[id]
		if !ok {
			c = Channel{ID: id} // gone: its mark goes too
		}
		s.setFailing(c)
	}
}
