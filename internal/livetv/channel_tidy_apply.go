package livetv

import (
	"context"
	"hash/maphash"
	"time"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

func tidyEligible(c Channel) bool { return c.Kind == "iptv" && c.SourceID != "" && c.MergedInto == "" }

func ownerNamed(c Channel) bool {
	if c.ProviderName != "" {
		return !automaticName(c.Tidy)
	}
	id := c.PlaylistIdentity
	return id != nil && id.Label != "" && id.Label != stableID(id.Family, c.Name, c.TvgName, normGroup(c.Group))
}

type tidyLookup struct {
	scheduled  bool
	lead, stay time.Duration // see eventWindow
	edges      []int64
	generation int64
	byID       map[string]*ChannelTidy
	groups     map[tidyGroup]*groupEvidence
	rebuilt    int
	buildTime  time.Duration
}
type groupEvidence struct {
	stamp      uint64
	collisions map[string]bool
}

var labelSeed = maphash.MakeSeed()

func (l *tidyLookup) show(c Channel) Channel {
	if l == nil {
		return c
	}
	return withLabel(c, l.byID[c.ID])
}
func withLabel(c Channel, t *ChannelTidy) Channel {
	c = rawChannel(c)
	c.labelChecked = true
	c.Tidy = t
	if automaticName(t) {
		c.ProviderName, c.Name = c.Name, t.DisplayName
	}
	return c
}
func (s *Service) currentLabels(ctx context.Context) (*tidyLookup, error) {
	if !s.tidyActive.Load() {
		return nil, nil
	}
	_, err := s.channelSummaries(ctx)
	return s.tidyIndex.Load(), err
}
func rawSummary(c ChannelSummary) ChannelSummary {
	if automaticName(c.Tidy) {
		c.Name, c.ProviderName = c.ProviderName, ""
	}
	c.Tidy = nil
	return c
}

func collisionKey(name string) string {
	return cases.Fold().String(norm.NFC.String(name))
}

// Fixed tags only. Owner edits and kept stations never enter the collision count.
func presentation(name string) *ChannelTidy {
	l := readChannelLabel(name, time.Time{}, nil)
	if l.Heading {
		return &ChannelTidy{Heading: true}
	}
	if l.Radio || l.Continuous || l.Empty || l.EventTitle != "" || l.Clean == "" || utf8.RuneCountInString(l.Clean) > 200 {
		return nil
	}
	return &ChannelTidy{DisplayName: l.Clean, CleanName: l.Clean != name}
}

func (s *Service) projectLabels(ctx context.Context, list []ChannelSummary, p tidyPolicy) (*tidyLookup, error) {
	start := time.Now()
	m, err := s.compileTidy(ctx, p)
	if err != nil {
		return nil, err
	}
	out := &tidyLookup{byID: map[string]*ChannelTidy{}, groups: map[tidyGroup]*groupEvidence{}}
	previous := s.tidyIndex.Load()
	positions := map[tidyGroup][]int{}
	for i := range list {
		c := rawSummary(list[i])
		if c.Kind != "iptv" || c.SourceID == "" || c.MergedInto != "" || !m.covers(targetFromSummary(c)) {
			continue
		}
		if m.keep[c.ID] {
			out.byID[c.ID] = &ChannelTidy{KeepOriginal: true}
			continue
		}
		if c.ownerLabel {
			continue
		}
		k := tidyGroup{SourceID: c.SourceID, Group: c.Group}
		if out.groups[k] == nil {
			out.groups[k] = &groupEvidence{}
		}
		out.groups[k].stamp += maphash.Comparable(labelSeed, [2]string{c.ID, c.Name})
		positions[k] = append(positions[k], i)
	}
	for k, rows := range positions {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		g := out.groups[k]
		if previous != nil && previous.groups[k] != nil && previous.groups[k].stamp == g.stamp {
			out.groups[k] = previous.groups[k]
			for _, i := range rows {
				id := list[i].ID
				if t := previous.byID[id]; t != nil && t.Event == nil {
					out.byID[id] = t
				}
			}
			continue
		}
		out.rebuilt++
		first := make(map[string]string, len(rows))
		for _, i := range rows {
			c := rawSummary(list[i])
			t := presentation(c.Name)
			if t == nil {
				continue
			}
			if !t.Heading {
				key := collisionKey(t.DisplayName)
				if id, ok := first[key]; ok {
					delete(out.byID, id)
					if g.collisions == nil {
						g.collisions = map[string]bool{}
					}
					g.collisions[key] = true
					continue
				}
				first[key] = c.ID
				if !t.CleanName {
					continue
				}
			}
			out.byID[c.ID] = t
		}
	}
	if err := s.scheduleLabels(ctx, list, p, out); err != nil {
		return nil, err
	}
	out.buildTime = time.Since(start)
	return out, nil
}

// A restart shares the first lineup build. During refresh, read the current
// row and membership with the last completed collision set. Play stays raw.
func (s *Service) presentLabels(ctx context.Context, cs map[string]Channel) error {
	if !s.tidyActive.Load() || len(cs) == 0 {
		return nil
	}
	l := s.tidyIndex.Load()
	if l == nil {
		var err error
		l, err = s.currentLabels(ctx)
		if err != nil || l == nil {
			return err
		}
	}
	generation, err := tidyGeneration(ctx, s.o.DB)
	if err != nil {
		return err
	}
	if generation == l.generation {
		for id, c := range cs {
			cs[id] = l.show(c)
		}
		return nil
	}
	p, err := readTidyPolicy(ctx, s.o.DB)
	if err != nil {
		return err
	}
	if len(p.Schedule) > 0 {
		l, err = s.currentLabels(ctx)
		if err == nil {
			for id, c := range cs {
				cs[id] = l.show(c)
			}
		}
		return err
	}
	m, err := s.compileTidy(ctx, p)
	if err != nil {
		return err
	}
	for id, c := range cs {
		if !tidyEligible(c) || !m.covers(targetFromChannel(c)) {
			continue
		}
		var t *ChannelTidy
		if p.Keep[id] {
			t = &ChannelTidy{KeepOriginal: true}
		} else if !ownerNamed(c) {
			t = presentation(c.Name)
			g := l.groups[tidyGroup{SourceID: c.SourceID, Group: c.Group}]
			if t != nil && !t.Heading && (!t.CleanName || g != nil && g.collisions[collisionKey(t.DisplayName)]) {
				t = nil
			}
		}
		cs[id] = withLabel(c, t)
	}
	return nil
}
