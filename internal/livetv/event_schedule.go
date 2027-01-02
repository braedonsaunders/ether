// SPDX-License-Identifier: GPL-3.0-only
// Event windows adapted from Sports & Live Events (src/plugin.ts,
// 151d3b8, retained at 4eafec77), copyright (C) 2026 Kakasanti (drondeseries) and Sports &
// Live Events contributors. Modified for Ether's channel schedule
// on 2026-12-29. See LICENSE and THIRD_PARTY_NOTICES.md.
package livetv

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// ChannelEvent identifies one use of a rotating slot. An empty slot has no
// window. Unknown labels have no ChannelEvent and remain ordinary channels.
type ChannelEvent struct {
	Key           string    `json:"key,omitempty"`
	Title         string    `json:"title,omitempty"`
	FirstSeen     time.Time `json:"firstSeen,omitempty"`
	Start         time.Time `json:"start,omitempty"`
	End           time.Time `json:"end,omitempty"`
	Empty         bool      `json:"empty,omitempty"`
	Estimated     bool      `json:"estimated,omitempty"`
	InferredStart bool      `json:"inferredStart,omitempty"`
	// BackupFor is the number of the channel of the same game this one is a
	// backup of.
	BackupFor string `json:"backupFor,omitempty"`
}

// How long a game channel is listed before its start and after its end unless
// the owner says otherwise.
const eventMargin = time.Hour

func (l *tidyLookup) eventWindow() (lead, stay time.Duration) {
	lead, stay = eventMargin, eventMargin
	if l != nil && l.lead > 0 {
		lead = l.lead
	}
	if l != nil && l.stay > 0 {
		stay = l.stay
	}
	return lead, stay
}

// listingWindow applies only to new viewer requests. Existing inputs, recordings
// and the owner editor keep access to the underlying slot. Daily playlists need
// tonight's channels at the morning refresh. Playback IDs do not change.
func (s *Service) listingWindow(ctx context.Context) (ahead, after time.Duration) {
	ahead, after = s.tidyIndex.Load().eventWindow()
	switch core.LiveApp(ctx) {
	case "m3u", "xtream":
		ahead = 24 * time.Hour
	}
	return ahead, after
}
func (e *ChannelEvent) inWindow(at time.Time, ahead, after time.Duration) bool {
	return e == nil || (!e.Empty && !e.Start.After(at.Add(ahead)) && e.End.After(at.Add(-after)))
}

func scheduledLabel(c Channel, since int64) *ChannelEvent {
	raw := c.sourceName()
	if c.EventSeen != 0 {
		since = c.EventSeen
	}
	at := time.Unix(since, 0).UTC()
	zone := time.UTC
	if c.Timezone != "" {
		if z, err := time.LoadLocation(c.Timezone); err == nil {
			zone = z
		}
	}
	label := readChannelLabel(raw, at, zone)
	if !label.Empty && label.Start.IsZero() {
		return nil
	}
	return eventFromLabel(label, raw, nil, at)
}

func (s *Service) scheduleLabels(ctx context.Context, list []ChannelSummary, p tidyPolicy, out *tidyLookup) error {
	if len(p.Schedule) == 0 {
		return nil
	}
	out.scheduled = true
	out.lead, out.stay = time.Duration(p.EventLead)*time.Minute, time.Duration(p.EventStay)*time.Minute
	lead, stay := out.eventWindow()
	m, err := s.compileTidy(ctx, tidyPolicy{Groups: p.Schedule})
	if err != nil {
		return err
	}
	numbers := make(map[string]string, len(list))
	for _, row := range list {
		numbers[row.ID] = row.Number
	}
	var mapped [][2]string
	for _, row := range list {
		c := channelFromSummary(rawSummary(row))
		if row.MergedInto != "" || !tidyEligible(c) || !m.covers(targetFromChannel(c)) {
			continue
		}
		e := scheduledLabel(c, p.ScheduleSince)
		if e == nil {
			continue
		}
		e.BackupFor = numbers[row.EventPrimary]
		t := &ChannelTidy{Event: e}
		if !e.Empty {
			if !row.ownerLabel {
				t.DisplayName = e.Title
				t.CleanName = true
			}
			out.edges = append(out.edges, e.Start.Add(-lead).Unix(), e.End.Add(stay).Unix())
		}
		if e.Empty && c.GuideID != "" {
			mapped = append(mapped, [2]string{guideSource(c), c.GuideID})
		}
		out.byID[c.ID] = t
	}
	if len(mapped) > 0 {
		if err := s.slotBoundaries(ctx, mapped, out); err != nil {
			return err
		}
	}
	sort.Slice(out.edges, func(i, j int) bool { return out.edges[i] < out.edges[j] })
	return nil
}

func (l *tidyLookup) lastBoundary(now time.Time) int64 {
	if l != nil {
		i := sort.Search(len(l.edges), func(i int) bool { return l.edges[i] > now.Unix() })
		if i > 0 {
			return l.edges[i-1]
		}
	}
	return 0
}
func pinLabel(c Channel) string {
	if c.Tidy != nil && c.Tidy.Event != nil {
		return "PPV " + c.Number
	}
	return c.displayName()
}

// Only discovery and guide presentation use this filter. DVR planning
// needs the provider airings even for slots missing from a viewer list.
func (s *Service) eventListed(ctx context.Context, c Channel) bool {
	if c.Tidy == nil || c.Tidy.Event == nil || frontend.ProviderAirings(ctx) {
		return true
	}
	ahead, after := s.listingWindow(ctx)
	return c.Tidy.Event.inWindow(s.availabilityNow(ctx), ahead, after)
}

// A guide label has no airing identity. Fill only uncovered time, before
// filtering real programmes, so a blocked title never turns into a gap.
func (s *Service) gapLabel(c Channel, start, stop time.Time) (Programme, bool) {
	l := s.tidyIndex.Load()
	if l == nil || !l.scheduled || c.Kind != "iptv" || c.PINLocked || len(c.PINLockedTitles) > 0 {
		return Programme{}, false
	}
	id := ""
	if c.Tidy != nil && c.Tidy.Event != nil {
		e := c.Tidy.Event
		start, stop = maxTime(start, e.Start), minTime(stop, e.End)
		// Only the segment at kickoff can be marked. Other gaps and DVR
		// lookups must never acquire a programme identity.
		if start.Equal(e.Start) && e.Key != "" && !e.InferredStart {
			id = eventReminderID(c, e)
		}
	}
	if !stop.After(start) {
		return Programme{}, false
	}
	if id == "" {
		id = fmt.Sprintf("gap:%s:%d", c.ID, start.UnixMilli())
	}
	return Programme{GuideGap: true, ID: id, ChannelID: c.ID, Start: start, End: stop, Item: Item{Title: c.displayName(), DurationMS: stop.Sub(start).Milliseconds()}}, true
}

// Cache only transition times, never titles. A client that cached the
// lineup before a slot appeared must refresh even without another import.
func (s *Service) slotBoundaries(ctx context.Context, keys [][2]string, out *tidyLookup) error {
	lead, stay := out.eventWindow()
	form, err := s.guideForm(ctx)
	if err != nil {
		return err
	}
	data, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	rows, err := s.o.DB.QueryContext(ctx, `WITH ch(source_id,channel_id) AS (`+guideKeySet(s.o.DB)+`)
 SELECT DISTINCT p.start_ms,p.end_ms FROM ch CROSS JOIN `+form.rows("ch.source_id", "ch.channel_id")+` AND `+form.endsAfter("?2"), string(data), s.o.Now().Add(-stay).UnixMilli())
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var start, end int64
		if err := rows.Scan(&start, &end); err != nil {
			return err
		}
		out.edges = append(out.edges, start/1000-int64(lead/time.Second), start/1000, end/1000, end/1000+int64(stay/time.Second))
	}
	return rows.Err()
}
