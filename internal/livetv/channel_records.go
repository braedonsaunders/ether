package livetv

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"sync"
)

// sharedRecordBytes is from what size on readers share an unpacked channel. An
// own channel made of series holds thousands of titles, megabytes of them; the
// lineup, the guide and three background loops each kept a copy of their own.
const sharedRecordBytes = 32 << 10

// channelRecords unpacks a large stored channel once for all who read it. The same
// bytes are the same channel, so nobody can be given an older one. As in
// allChannels, what a reader gets is shared and must not be written into; whoever
// changes a channel unpacks the stored row for itself.
type channelRecords struct {
	mu   sync.Mutex
	byID map[string]*channelRecord

	// The own channels as they are at one number of the lineup.
	load       snapshotLoadGate
	generation int64
	current    map[string]Channel
}

type channelRecord struct {
	sum     [sha256.Size]byte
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
	record.once.Do(func() { record.err = json.Unmarshal(raw, &record.channel) })
	return record.channel, record.err
}

// keep forgets the channels that are not in the lineup any more.
func (r *channelRecords) keep(lineup map[string]int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id := range r.byID {
		if _, ok := lineup[id]; !ok {
			delete(r.byID, id)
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
	if _, err := s.readChannelsByIDs(ctx, pending, out); err != nil {
		return nil, err
	}
	for _, id := range pending {
		if c, ok := out[id]; ok {
			r.current[id] = c
		}
	}
	return out, nil
}
