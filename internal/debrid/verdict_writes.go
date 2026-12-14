package debrid

import (
	"context"
	"database/sql"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

const torrentVerdictInsert = `INSERT INTO debrid_torrents (provider_id, info_hash, torrent_id, cached, checked_at) VALUES `
const torrentVerdictUpdate = `
ON CONFLICT (provider_id, info_hash) DO UPDATE SET
  torrent_id = CASE WHEN excluded.torrent_id <> '' THEN excluded.torrent_id ELSE debrid_torrents.torrent_id END,
  cached = excluded.cached,
  checked_at = excluded.checked_at`

type torrentVerdict struct {
	providerID, hash, torrentID string
	cached                      int
	at                          time.Time
}

func (v torrentVerdict) key() string { return knownKey(v.providerID, v.hash) }

type verdictWritesKey struct{}

type verdictWrites struct {
	mu      sync.Mutex
	closed  bool
	pending map[*Service]map[string]torrentVerdict
}

// DeferVerdictWrites keeps discovery verdicts in memory and batches durable
// writes after the response handler returns. Acquisition writes still persist
// immediately because other nodes use them to coordinate provider adds.
func DeferVerdictWrites(ctx context.Context) (context.Context, func()) {
	w := &verdictWrites{pending: make(map[*Service]map[string]torrentVerdict)}
	return context.WithValue(ctx, verdictWritesKey{}, w), func() {
		w.mu.Lock()
		pending := w.pending
		w.pending, w.closed = nil, true
		w.mu.Unlock()
		for s, batch := range pending {
			s.verdictWriter.enqueue(s, batch)
		}
	}
}

func (s *Service) persistTorrentVerdicts(ctx context.Context, rows []torrentVerdict) {
	if s.db == nil || len(rows) == 0 {
		return
	}
	if w, ok := ctx.Value(verdictWritesKey{}).(*verdictWrites); ok {
		w.mu.Lock()
		if !w.closed {
			batch := w.pending[s]
			if batch == nil {
				batch = make(map[string]torrentVerdict, len(rows))
				w.pending[s] = batch
			}
			for _, v := range rows {
				if prior, ok := batch[v.key()]; !ok || !v.at.Before(prior.at) {
					batch[v.key()] = v
				}
			}
			w.mu.Unlock()
			return
		}
		w.mu.Unlock()
		// A shared source search can finish after the response.
		batch := make(map[string]torrentVerdict, len(rows))
		for _, v := range rows {
			batch[v.key()] = v
		}
		s.verdictWriter.enqueue(s, batch)
		return
	}
	s.writeTorrentVerdicts(ctx, s.db, rows, false)
}

// CarryVerdictWrites preserves the response scope when a shared live search
// moves onto a service context with its own lifetime.
func CarryVerdictWrites(dst, src context.Context) context.Context {
	if w, ok := src.Value(verdictWritesKey{}).(*verdictWrites); ok {
		return context.WithValue(dst, verdictWritesKey{}, w)
	}
	return dst
}

type verdictWriter struct {
	mu       sync.Mutex
	pending  map[string]torrentVerdict
	payloads map[string]*payloadWrite
	files    []answerFileWrite
	paces    map[*accountPacer]struct{}
	running  bool
	closed   bool
	wg       sync.WaitGroup
}

func (w *verdictWriter) enqueue(s *Service, batch map[string]torrentVerdict) {
	w.mu.Lock()
	defer w.mu.Unlock()
	db := s.db
	if w.closed || db == nil {
		return
	}
	if w.pending == nil {
		w.pending = batch
	} else {
		for key, v := range batch {
			if prior, ok := w.pending[key]; !ok || !v.at.Before(prior.at) {
				w.pending[key] = v
			}
		}
	}
	w.startLocked(s, db)
}

func (w *verdictWriter) enqueuePace(s *Service, p *accountPacer) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	if w.paces == nil {
		w.paces = make(map[*accountPacer]struct{})
	}
	w.paces[p] = struct{}{}
	w.startLocked(s, p.answers.db)
}

func (w *verdictWriter) startLocked(s *Service, db *sql.DB) {
	if !w.running {
		w.running = true
		w.wg.Add(1)
		go w.run(s, db)
	}
}

func (w *verdictWriter) run(s *Service, db *sql.DB) {
	defer w.wg.Done()
	for {
		w.mu.Lock()
		batch := w.pending
		w.pending = nil
		var payloadDB *sql.DB
		payloads := make(map[string]*payloadWrite)
		for key, p := range w.payloads {
			if payloadDB == nil {
				payloadDB = p.db
			}
			if p.db != payloadDB {
				continue
			}
			payloads[key] = p
			if len(payloads) == 8 {
				break
			}
		}
		var fills []answerFileWrite
		cut := min(8, len(w.files))
		if cut > 0 {
			fills = append(fills, w.files[:cut]...)
			clear(w.files[:cut])
			w.files = w.files[cut:]
		}
		paces := w.paces
		w.paces = nil
		if len(batch) == 0 && len(payloads) == 0 && len(fills) == 0 && len(paces) == 0 {
			w.running = false
			w.mu.Unlock()
			return
		}
		w.mu.Unlock()
		rows := make([]torrentVerdict, 0, len(batch))
		for _, v := range batch {
			rows = append(rows, v)
		}
		s.safelyFlush("torrent verdicts", func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			s.writeTorrentVerdicts(ctx, db, rows, true)
		})
		s.safelyFlush("payloads", func() { w.flushPayloads(s, payloadDB, payloads) })
		s.safelyFlush("pack files", func() { s.flushAnswerFiles(db, fills) })
		for p := range paces {
			s.safelyFlush("add pacing", func() {
				if err := p.flushPendingAdds(); err != nil {
					s.log.Debug("debrid: save add pacing", "err", err)
				}
			})
		}
	}
}

// A failed cache fill must leave the worker free to drain later fills.
func (s *Service) safelyFlush(kind string, flush func()) {
	defer func() {
		if recover() != nil {
			s.log.Error("debrid: cache writer panic", "kind", kind, "stack", string(debug.Stack()))
		}
	}()
	flush()
}

func (w *verdictWriter) close() {
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
	w.wg.Wait()
}

func (s *Service) writeTorrentVerdicts(ctx context.Context, db *sql.DB, rows []torrentVerdict, deferred bool) {
	update := torrentVerdictUpdate
	if deferred {
		// A delayed discovery answer must not overwrite a newer DB row or
		// an acquisition recorded in the same second.
		update += `
WHERE debrid_torrents.checked_at < excluded.checked_at
   OR (debrid_torrents.checked_at = excluded.checked_at AND (debrid_torrents.torrent_id = '' OR excluded.torrent_id <> ''))`
	}
	for chunk := range store.Chunks(rows, 128) {
		keys := make([]string, 0, len(chunk))
		args := make([]any, 0, 5*len(chunk))
		seen := make(map[string]bool, len(chunk))
		s.knownMu.Lock()
		for _, v := range chunk {
			key := v.key()
			if seen[key] || (deferred && s.known[key].observed.After(v.at)) {
				continue
			}
			seen[key] = true
			keys = append(keys, key)
			args = append(args, v.providerID, v.hash, v.torrentID, v.cached, v.at.Unix())
		}
		s.knownMu.Unlock()
		if len(keys) == 0 {
			continue
		}
		_, err := db.ExecContext(ctx, torrentVerdictInsert+
			strings.TrimSuffix(strings.Repeat("(?,?,?,?,?),", len(keys)), ",")+update, args...)
		if err != nil {
			s.log.Debug("debrid: record torrent verdicts", "err", err)
			continue
		}
		s.notifyKnown(keys...)
	}
}
