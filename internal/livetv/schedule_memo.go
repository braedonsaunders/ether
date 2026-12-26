package livetv

import "time"

// refsOf points at each title of a list. An order is made of these: a guide puts a
// channel's titles into one for every block of every day it walks over, and most of
// them never air, so the titles themselves are copied only when they go on air.
func refsOf(items []Item) []*Item {
	if len(items) == 0 {
		return nil
	}
	refs := make([]*Item, len(items))
	for i := range items {
		refs[i] = &items[i]
	}
	return refs
}

// scheduleMemo keeps, while one schedule is made, what each of its days would make
// again. It belongs to that one call and is never shared.
type scheduleMemo struct {
	sourced map[sourcedList][]*Item
	single  map[sourcedItem]*Item
	reels   map[reelDay][]ReelClip
}

type sourcedList struct {
	first *Item
	count int
	id    string
	keep  bool
}

type sourcedItem struct {
	item *Item
	id   string
}

type reelDay struct {
	reel *ReelSnapshot
	day  int64
}

// withSource is a saved list with the source its titles come from. keep leaves
// the ones that name a source already.
func (m *scheduleMemo) withSource(items []Item, id string, keep bool) []*Item {
	if len(items) == 0 {
		return nil
	}
	key := sourcedList{&items[0], len(items), id, keep}
	if m != nil {
		if refs, ok := m.sourced[key]; ok {
			return refs
		}
	}
	refs := refsOf(items)
	for i := range items {
		if from := items[i].SourceID; from != id && (from == "" || !keep) {
			// One of them needs a name: copy the list once.
			named := append([]Item(nil), items...)
			for k := range named {
				if named[k].SourceID == "" || !keep {
					named[k].SourceID = id
				}
			}
			refs = refsOf(named)
			break
		}
	}
	if m != nil {
		if m.sourced == nil {
			m.sourced = map[sourcedList][]*Item{}
		}
		m.sourced[key] = refs
	}
	return refs
}

// oneWithSource is a title that names no source yet, with one.
func (m *scheduleMemo) oneWithSource(item *Item, id string) *Item {
	key := sourcedItem{item, id}
	if m != nil {
		if named, ok := m.single[key]; ok {
			return named
		}
	}
	named := *item
	named.SourceID = id
	if m != nil {
		if m.single == nil {
			m.single = map[sourcedItem]*Item{}
		}
		m.single[key] = &named
	}
	return &named
}

// dailyClips is the order of a reel's commercials on one day. Its caller must not
// write into it.
func (c Channel) dailyClips(at time.Time) []ReelClip {
	key := reelDay{c.reel, dayStart(at, zoneOf(c.Timezone)).Unix()}
	if c.memo != nil {
		if clips, ok := c.memo.reels[key]; ok {
			return clips
		}
	}
	clips := orderBy(c.reel.Clips, func(clip ReelClip) uint64 { return stepHash(c.Seed, key.day, int64Hash(clip.ID)) })
	if c.memo != nil {
		if c.memo.reels == nil {
			c.memo.reels = map[reelDay][]ReelClip{}
		}
		c.memo.reels[key] = clips
	}
	return clips
}
