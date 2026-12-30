package livetv

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"slices"
	"sync"
)

// sharedRecordBytes is from what size on readers share an unpacked channel. An
// own channel made of series holds thousands of titles, megabytes of them; the
// lineup, the guide and three background loops each kept a copy of their own.
const sharedRecordBytes = 32 << 10

// sharedListBytes is the same for a list of titles inside a channel.
const sharedListBytes = 2 << 10

// channelRecords unpacks a large stored channel once for all who read it. The same
// bytes are the same channel, so nobody can be given an older one. As in
// allChannels, what a reader gets is shared and must not be written into; whoever
// changes a channel unpacks the stored row for itself.
type channelRecords struct {
	mu   sync.Mutex
	byID map[string]*channelRecord
	// lists are the lists of titles in them. A series airs in several blocks of a
	// channel and on several channels, each with all its episodes.
	lists map[[sha256.Size]byte][]Item

	// The own channels as they are at one number of the lineup.
	load       snapshotLoadGate
	generation int64
	current    map[string]Channel
}

type channelRecord struct {
	sum     [sha256.Size]byte
	lists   [][sha256.Size]byte // channelRecords.mu
	once    sync.Once
	channel Channel
	err     error
}

func (r *channelRecords) unpack(id string, raw []byte) (Channel, error) {
	if r == nil || len(raw) < sharedRecordBytes {
		var c Channel
		err := json.Unmarshal(raw, &c)
		return c, err
	}
	sum := sha256.Sum256(raw)
	r.mu.Lock()
	record := r.byID[id]
	if record == nil || record.sum != sum {
		if r.byID == nil {
			r.byID = map[string]*channelRecord{}
		}
		record = &channelRecord{sum: sum}
		r.byID[id] = record
	}
	r.mu.Unlock()
	record.once.Do(func() { record.err = r.unpackRecord(raw, record) })
	return record.channel, record.err
}

// unpackRecord is json.Unmarshal, but takes a list that it has from another place.
func (r *channelRecords) unpackRecord(raw []byte, record *channelRecord) error {
	titles := jsonv2.UnmarshalFromFunc(func(dec *jsontext.Decoder, items *[]Item) error {
		text, err := dec.ReadValue()
		if err != nil {
			return err
		}
		if len(text) < sharedListBytes {
			return json.Unmarshal(text, items)
		}
		sum := sha256.Sum256(text)
		r.mu.Lock()
		known, ok := r.lists[sum]
		r.mu.Unlock()
		if !ok {
			var list []Item
			if err := json.Unmarshal(text, &list); err != nil {
				return err
			}
			known = append(make([]Item, 0, len(list)), list...) // no room behind it
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if first, ok := r.lists[sum]; ok {
			known = first
		} else {
			if r.lists == nil {
				r.lists = map[[sha256.Size]byte][]Item{}
			}
			r.lists[sum] = known
		}
		record.lists = append(record.lists, sum)
		*items = slices.Clip(known)
		return nil
	})
	return jsonv2.Unmarshal(raw, &record.channel, json.DefaultOptionsV1(), jsonv2.WithUnmarshalers(titles))
}

// keep forgets the channels that are not in the lineup any more, and the lists that
// none of the others has.
func (r *channelRecords) keep(lineup map[string]int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id := range r.byID {
		if _, ok := lineup[id]; !ok {
			delete(r.byID, id)
		}
	}
	used := map[[sha256.Size]byte]bool{}
	for _, record := range r.byID {
		for _, sum := range record.lists {
			used[sum] = true
		}
	}
	for sum := range r.lists {
		if !used[sum] {
			delete(r.lists, sum)
		}
	}
}

// ownChannels adds the stored channels of ids to out. While the lineup keeps its
// number they are not read again: every write to a channel raises it.
func (s *Service) ownChannels(ctx context.Context, ids []string, out map[string]Channel) (map[string]Channel, error) {
	r := &s.records
	if err := r.load.acquire(ctx); err != nil {
		return nil, err
	}
	defer r.load.release()
	// The number is read before the rows: a write in between leaves an older
	// number on newer rows, and the next reader reads them again.
	var generation int64
	if err := s.o.DB.QueryRowContext(ctx, `SELECT generation FROM livetv_channel_epoch WHERE id=1`).Scan(&generation); err != nil {
		return nil, err
	}
	if r.generation != generation || r.current == nil {
		r.generation, r.current = generation, map[string]Channel{}
	}
	var pending []string
	for _, id := range ids {
		if c, ok := r.current[id]; ok {
			out[id] = c
		} else {
			pending = append(pending, id)
		}
	}
	if len(pending) == 0 {
		return out, nil
	}
	if _, err := s.readRawChannelsByIDs(ctx, pending, out); err != nil {
		return nil, err
	}
	for _, id := range pending {
		if c, ok := out[id]; ok {
			r.current[id] = c
		}
	}
	return out, nil
}
