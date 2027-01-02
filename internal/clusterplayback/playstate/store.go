// Package playstate holds the full-server coordinator's sealed binding.
// The coordinator and the session broker both use it, without a dependency
// from the broker on the encoder runtime.
package playstate

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

var ErrDenied = errors.New("clusterplayback: denied")
var ErrPending = errors.New("clusterplayback: responsibility pending")
var now = store.ClockMillisSQL(store.Postgres)

const lease = 2 * time.Second
const idle = 10 * time.Minute

type PlayRecord struct {
	ID, Kind, Alias, Device, Node, Boot string
	Viewer, Epoch, Version              int64
	Expires                             time.Time
	Payload                             json.RawMessage
	Age                                 time.Duration // since this opening began; orders Plex openings at Save
	wait                                time.Duration
	Pending                             bool // another boot still has time on its lease at lookup
}

type Sealer interface {
	Seal(string, []byte) (string, error)
	Unseal(string, string) ([]byte, error)
}
type key struct{ kind, id string }
type ticket struct {
	epoch   int64
	checked time.Time
	newest  PlayRecord  // what this owner last saved, with its binding
	unsaved bool        // the row has not taken it yet
	writer  *sync.Mutex // one writer per play
}
type PlayStore struct {
	CommonOutage func() bool
	HeardFrom    func() time.Time
	held         map[key]ticket
	lastTick     time.Time
	frozen       bool
	lost         func()

	Leader          func() bool
	Live            func(context.Context, string, string) (bool, error)
	db              *sql.DB
	seal            Sealer
	node, boot      string
	enabled         atomic.Bool
	draining        atomic.Bool
	slow            atomic.Bool
	participated    atomic.Bool
	beforeWrite     func() // tests put a renewal between a save and its write
	mu              sync.Mutex
	running, closed bool
	wake            uint64
	ctx             context.Context
	cancel          context.CancelFunc
	wg              sync.WaitGroup
}

func New(db *sql.DB, seal Sealer, node, boot string) *PlayStore {
	ctx, cancel := context.WithCancel(context.Background())
	return &PlayStore{held: make(map[key]ticket), db: db, seal: seal, node: node, boot: boot, ctx: ctx, cancel: cancel}
}
func (s *PlayStore) SetEnabled(v bool) {
	if v {
		s.participated.Store(true)
	}
	s.enabled.Store(v)
}
func (s *PlayStore) Enabled() bool { return s != nil && s.enabled.Load() && !s.draining.Load() }
func (s *PlayStore) Owns(p PlayRecord) bool {
	return s != nil && p.Node == s.node && p.Boot == s.boot && p.Epoch > 0
}

// BeginDrain closes admission immediately, before membership catches up.
func (s *PlayStore) BeginDrain()    { s.draining.Store(true) }
func (s *PlayStore) Draining() bool { return s.draining.Load() }

// Release gives up just this boot's plays and names them. The next request
// need not wait for a heartbeat timeout. A released row cannot be renewed or
// modified.
func (s *PlayStore) Release(ctx context.Context) ([]string, error) {
	if s == nil {
		return nil, nil
	}
	s.mu.Lock()
	running := s.running
	s.mu.Unlock()
	if !running {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `UPDATE clusterplayback_plays SET deadline=0 WHERE node=? AND boot=? AND stopped=0 AND deadline>0 RETURNING kind,session,alias`, s.node, s.boot)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var kind, id, alias string
		if err = rows.Scan(&kind, &id, &alias); err != nil {
			return nil, err
		}
		ids = append(ids, id)
		if kind == "live" && alias != "" {
			ids = append(ids, alias)
		}
	}
	return ids, rows.Err()
}

func (s *PlayStore) Close() {
	s.mu.Lock()
	s.closed = true
	s.cancel()
	s.mu.Unlock()
	s.wg.Wait()
}

func (p PlayRecord) purpose() string {
	return fmt.Sprintf("play/%q/%q/%q/%d/%q/%d", p.Kind, p.ID, p.Alias, p.Viewer, p.Device, p.Version)
}

var active = " stopped=0 AND expires>" + now
var eligible = ` EXISTS(SELECT 1 FROM cluster_nodes WHERE id=? AND incarnation=? AND draining=0 AND CAST(caps AS jsonb)->>'playTakeover'='true')`

const cols = "kind,session,alias,viewer,device,node,boot,epoch,version,expires,binding"

func (s *PlayStore) read(row interface{ Scan(...any) error }) (PlayRecord, error) {
	var p PlayRecord
	var expires int64
	var sealed string
	var remaining int64
	err := row.Scan(&p.Kind, &p.ID, &p.Alias, &p.Viewer, &p.Device, &p.Node, &p.Boot, &p.Epoch, &p.Version, &expires, &sealed, &remaining)
	if errors.Is(err, sql.ErrNoRows) {
		return p, core.ErrNotFound
	}
	if err != nil {
		return p, err
	}
	p.wait = time.Duration(remaining) * time.Millisecond
	p.Pending = remaining > 0 && !s.Owns(p)
	p.Expires = time.UnixMilli(expires)
	p.Payload, err = s.seal.Unseal(p.purpose(), sealed)
	return p, err
}

func (s *PlayStore) Lookup(ctx context.Context, kind, id string) (PlayRecord, error) {
	if id == "" {
		return PlayRecord{}, core.ErrNotFound
	}
	return s.read(s.db.QueryRowContext(ctx, "SELECT "+cols+",deadline-"+now+" FROM clusterplayback_plays WHERE kind=? AND (session=? OR (kind='live' AND alias=?)) AND "+active, kind, id, id))
}

func (s *PlayStore) List(ctx context.Context, kind string, viewer int64, device string) ([]PlayRecord, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+cols+",deadline-"+now+" FROM clusterplayback_plays WHERE kind=? AND viewer=? AND (device=? OR CAST(? AS TEXT)='') AND "+active, kind, viewer, device, device)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PlayRecord
	for rows.Next() {
		p, e := s.read(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *PlayStore) Save(ctx context.Context, p PlayRecord) (PlayRecord, error) {
	if p.ID == "" || p.Kind == "" || p.Viewer <= 0 || len(p.Payload) > 512<<10 || !json.Valid(p.Payload) {
		return PlayRecord{}, ErrDenied
	}
	create := p.Epoch == 0
	if create {
		if !s.Enabled() {
			return PlayRecord{}, ErrDenied
		}
		p.Node, p.Boot, p.Epoch, p.Version = s.node, s.boot, 1, 0
	} else if !s.Owns(p) {
		return PlayRecord{}, ErrDenied
	}
	// A Plex alias without a date is the nonce of a new opening. Lead it with
	// when that opening began, by the database's clock, so that aliases order
	// openings on every server.
	if p.Kind == "plex" && !strings.Contains(p.Alias, ".") {
		if p.Alias == "" {
			return PlayRecord{}, ErrDenied
		}
		var began int64
		if err := s.db.QueryRowContext(ctx, "SELECT "+now+"-CAST(? AS BIGINT)", p.Age.Milliseconds()).Scan(&began); err != nil {
			return PlayRecord{}, err
		}
		p.Alias = fmt.Sprintf("%d.%s", began, p.Alias)
	}
	p.Version++
	if !create {
		return s.update(ctx, p)
	}
	sealed, err := s.seal.Seal(p.purpose(), p.Payload)
	if err != nil {
		return PlayRecord{}, err
	}
	var expires int64
	// Plex clients choose and reuse their public transcode ID. A later
	// authenticated opening by the same viewer and device replaces the
	// record in any state. The new epoch fences whoever held it.
	conflict := " ON CONFLICT DO NOTHING"
	if p.Kind == "plex" {
		conflict = ` ON CONFLICT (kind,session) DO UPDATE SET
      node=excluded.node,boot=excluded.boot,alias=excluded.alias,
      epoch=clusterplayback_plays.epoch+1,version=1,stopped=0,
      deadline=excluded.deadline,expires=excluded.expires,binding=excluded.binding
     WHERE clusterplayback_plays.alias<excluded.alias
       AND clusterplayback_plays.viewer=excluded.viewer AND clusterplayback_plays.device=excluded.device`
	}
	err = s.db.QueryRowContext(ctx, `INSERT INTO clusterplayback_plays (`+cols+`,deadline)
 SELECT CAST(? AS TEXT),CAST(? AS TEXT),CAST(? AS TEXT),CAST(? AS BIGINT),CAST(? AS TEXT),CAST(? AS TEXT),CAST(? AS TEXT),1,1,`+now+`+?,CAST(? AS TEXT),`+now+`+? WHERE`+eligible+conflict+` RETURNING expires,epoch`, p.Kind, p.ID, p.Alias, p.Viewer, p.Device, p.Node, p.Boot, idle.Milliseconds(), sealed, lease.Milliseconds(), s.node, s.boot).Scan(&expires, &p.Epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return PlayRecord{}, ErrDenied
	}
	if err != nil {
		return PlayRecord{}, err
	}
	p.Expires = time.UnixMilli(expires)
	s.renew(p)
	return p, nil
}

// update keeps the owner's newest state in memory and writes it. A database
// that does not answer takes it with a later renewal, so a playing film, its
// reports and its player commands never wait on one. Only an answer can deny:
// the play is released, stopped or another boot's. The version is this store's
// to give: a caller's copy may be behind.
func (s *PlayStore) update(ctx context.Context, p PlayRecord) (PlayRecord, error) {
	p.Expires = time.Now().Add(idle)
	k := key{p.Kind, p.ID}
	s.mu.Lock()
	t, ok := s.held[k]
	if ok && t.epoch == p.Epoch {
		p.Version = t.newest.Version + 1
		t.newest, t.unsaved = p, true
		s.held[k] = t
	}
	s.mu.Unlock()
	if !ok || t.epoch != p.Epoch {
		return PlayRecord{}, ErrDenied
	}
	if s.beforeWrite != nil {
		s.beforeWrite()
	}
	if s.slow.Load() {
		return p, nil
	}
	t.writer.Lock()
	err := s.flush(context.WithoutCancel(ctx), k, p.Epoch)
	t.writer.Unlock()
	if errors.Is(err, ErrDenied) {
		return PlayRecord{}, err
	}
	if err != nil {
		s.slow.Store(true)
	}
	return p, nil
}

// flush writes what the owner saved and the row has not taken. The caller holds
// the play's writer, so writes cannot overtake each other.
func (s *PlayStore) flush(ctx context.Context, k key, epoch int64) error {
	s.mu.Lock()
	t, ok := s.held[k]
	s.mu.Unlock()
	if !ok || t.epoch != epoch {
		return ErrDenied
	}
	if !t.unsaved {
		return nil
	}
	return s.write(ctx, t.newest)
}

// write puts one state of an owned play in its row. The row may have it already,
// when the answer to an earlier write was lost.
func (s *PlayStore) write(ctx context.Context, p PlayRecord) error {
	sealed, err := s.seal.Seal(p.purpose(), p.Payload)
	if err != nil {
		return err
	}
	op, cancel := context.WithTimeout(ctx, lease/2)
	defer cancel()
	var version int64
	err = s.db.QueryRowContext(op, `UPDATE clusterplayback_plays SET version=?,alias=?,binding=?,expires=`+now+`+? WHERE kind=? AND session=? AND viewer=? AND device=? AND node=? AND boot=? AND epoch=? AND version<=? AND deadline>0 AND `+active+" RETURNING version", p.Version, p.Alias, sealed, idle.Milliseconds(), p.Kind, p.ID, p.Viewer, p.Device, s.node, s.boot, p.Epoch, p.Version).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrDenied
	}
	if err != nil {
		return err
	}
	k := key{p.Kind, p.ID}
	s.mu.Lock()
	if t, ok := s.held[k]; ok && t.epoch == p.Epoch && t.newest.Version == p.Version {
		t.unsaved = false
		s.held[k] = t
	}
	s.mu.Unlock()
	return nil
}

// Newest is an owned play as its owner last saved it, without the database.
func (s *PlayStore) Newest(kind, id string) (PlayRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.held[key{kind, id}]
	return t.newest, ok
}

// writeUnsaved gives a database that answers again what it missed. A renewal
// never waits for a play that is being written.
func (s *PlayStore) writeUnsaved() {
	s.mu.Lock()
	unsaved := make(map[key]ticket)
	for k, t := range s.held {
		if t.unsaved {
			unsaved[k] = t
		}
	}
	s.mu.Unlock()
	for k, t := range unsaved {
		if !t.writer.TryLock() {
			continue
		}
		err := s.flush(s.ctx, k, t.epoch)
		t.writer.Unlock()
		// A denial means the play has moved or ended: the renewal tells.
		if err != nil && !errors.Is(err, ErrDenied) {
			return
		}
	}
}

// Elsewhere reports a running server, not this one, that may take a play over.
func (s *PlayStore) Elsewhere(ctx context.Context) (bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,incarnation FROM cluster_nodes WHERE id<>? AND draining=0 AND CAST(caps AS jsonb)->>'playTakeover'='true'`, s.node)
	if err != nil {
		return false, err
	}
	var others [][2]string
	for rows.Next() {
		var other [2]string
		if err = rows.Scan(&other[0], &other[1]); err != nil {
			break
		}
		others = append(others, other)
	}
	if err = errors.Join(err, rows.Close(), rows.Err()); err != nil {
		return false, err
	}
	for _, other := range others {
		if s.Live == nil {
			return true, nil
		}
		if live, err := s.Live(ctx, other[0], other[1]); err != nil || live {
			return live, err
		}
	}
	return false, nil
}

// Claim changes the owner and the public directory in one transaction.
// An unresponsive peer is not evidence that its lease has ended.
func (s *PlayStore) Claim(ctx context.Context, p PlayRecord) (PlayRecord, error) {
	if s.draining.Load() {
		return PlayRecord{}, ErrDenied
	}
	if s.Owns(p) && s.Current(ctx, p) {
		latest, err := s.Lookup(ctx, p.Kind, p.ID)
		if err != nil {
			return PlayRecord{}, err
		}
		if !s.Owns(latest) || latest.Epoch != p.Epoch || latest.Version != p.Version {
			return PlayRecord{}, ErrDenied
		}
		return latest, nil
	}
	if !s.Owns(p) {
		if p.Pending {
			latest, err := s.Lookup(ctx, p.Kind, p.ID)
			if err != nil {
				return PlayRecord{}, err
			}
			if latest.Pending {
				return PlayRecord{}, ErrPending
			}
			if latest.Epoch != p.Epoch || latest.Version != p.Version {
				return PlayRecord{}, ErrDenied
			}
		}
		// On database return the first order of business is renewing our
		// own still-owned leases. A competing claim wins only by row CAS.
		if _, err := s.extend(ctx); err != nil {
			return PlayRecord{}, err
		}
		if s.Live != nil && p.wait <= 0 && p.wait > -24*time.Hour {
			live, err := s.Live(ctx, p.Node, p.Boot)
			if err != nil {
				return PlayRecord{}, err
			}
			if live && (s.HeardFrom == nil || time.Since(s.HeardFrom()) < lease) {
				// Give a still-live owner a full renewal interval after a shared
				// outage. An unanswered request does not bypass the database fence.
				select {
				case <-ctx.Done():
					return PlayRecord{}, ctx.Err()
				case <-time.After(lease / 3):
				}
			}
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PlayRecord{}, err
	}
	defer tx.Rollback()
	got, err := s.read(tx.QueryRowContext(ctx, `UPDATE clusterplayback_plays SET node=?,boot=?,epoch=epoch+1,expires=`+now+`+?,deadline=`+now+`+? WHERE kind=? AND session=? AND epoch=? AND version=? AND deadline<=`+now+" AND "+active+" AND "+eligible+" RETURNING "+cols+",0", s.node, s.boot, idle.Milliseconds(), lease.Milliseconds(), p.Kind, p.ID, p.Epoch, p.Version, s.node, s.boot))
	if errors.Is(err, core.ErrNotFound) {
		tx.Rollback()
		cur, e := s.Lookup(ctx, p.Kind, p.ID)
		if e != nil {
			return PlayRecord{}, e
		}
		if cur.Pending {
			return PlayRecord{}, ErrPending
		}
		return PlayRecord{}, ErrDenied
	}
	if err != nil {
		return PlayRecord{}, err
	}
	id := got.ID
	if got.Kind == "live" {
		id = got.Alias
	}
	if id != "" {
		result, e := tx.ExecContext(ctx, `UPDATE plex_sessions SET node_id=?,updated_at=`+now+` WHERE id=? AND node_id=? AND user_id=? AND active=1`, s.node, id, p.Node, got.Viewer)
		if e != nil {
			return PlayRecord{}, e
		}
		if n, _ := result.RowsAffected(); n == 0 && got.Kind != "live" {
			return PlayRecord{}, core.ErrNotFound
		}
	}
	if s.draining.Load() {
		return PlayRecord{}, ErrDenied
	}
	if err = tx.Commit(); err != nil {
		return PlayRecord{}, err
	}
	s.renew(got)
	return got, nil
}

func (s *PlayStore) Current(ctx context.Context, p PlayRecord) bool {
	if !s.Owns(p) {
		return false
	}
	var ok bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM clusterplayback_plays WHERE kind=? AND session=? AND node=? AND boot=? AND epoch=? AND deadline>`+now+" AND "+active+")", p.Kind, p.ID, s.node, s.boot, p.Epoch).Scan(&ok)
	return err == nil && ok
}

// A play ends in one of two ways, and every caller chooses. Stop is the
// viewer's, or the owner's: final, on whichever server the play runs and at
// whatever epoch. Retire is a server's own clean-up (a quiet app, an expiry, an
// error, a drain): it removes only what this boot holds at its own epoch.

// Stop is explicit, authenticated viewer intent. PostgreSQL rechecks this
// immutable identity under the update lock, even if claim or save won first.
// Clearing the payload also removes the capability and the adapter plan.
func (s *PlayStore) Stop(ctx context.Context, p PlayRecord) error {
	// The owner's Plex alias may be ahead of a row the database has not taken
	// yet: its own epoch then says that this is the same opening.
	ahead := int64(-1)
	s.mu.Lock()
	if t := s.held[key{p.Kind, p.ID}]; t.epoch == p.Epoch && t.unsaved && t.newest.Alias == p.Alias {
		ahead = p.Epoch
	}
	s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE clusterplayback_plays SET stopped=1,binding='',deadline=0,expires=`+now+`+86400000 WHERE kind=? AND session=? AND viewer=? AND device=? AND (kind<>'plex' OR alias=? OR (node=? AND boot=? AND epoch=?)) AND stopped=0`, p.Kind, p.ID, p.Viewer, p.Device, p.Alias, s.node, s.boot, ahead)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		var active bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM clusterplayback_plays WHERE kind=? AND session=? AND stopped=0)`, p.Kind, p.ID).Scan(&active); err != nil {
			return err
		}
		if active {
			return ErrDenied
		}
	} else if p.Kind != "live" {
		if _, err = tx.ExecContext(ctx, `UPDATE plex_sessions SET active=0 WHERE id=? AND user_id=? AND protocol=? AND (broker_managed=1 OR (protocol='plex' AND surface='plex'))`, p.ID, p.Viewer, p.Kind); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Retire is local cleanup, never authority to end a successor's play. over
// reports that nothing plays any more. When false, the play goes on at another
// server or may be taken by one, and this server has no end to announce.
func (s *PlayStore) Retire(ctx context.Context, p PlayRecord) (over bool, err error) {
	if s.Owns(p) {
		res, err := s.db.ExecContext(ctx, `UPDATE clusterplayback_plays SET stopped=1,binding='',deadline=0,expires=`+now+`+86400000 WHERE kind=? AND session=? AND node=? AND boot=? AND epoch=? AND deadline>0 AND stopped=0`, p.Kind, p.ID, s.node, s.boot, p.Epoch)
		if err != nil {
			return false, err
		}
		if n, err := res.RowsAffected(); err != nil || n > 0 {
			return err == nil, err
		}
	}
	var recorded bool
	err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM clusterplayback_plays WHERE kind=? AND session=? AND `+active+")", p.Kind, p.ID).Scan(&recorded)
	return err == nil && !recorded, err
}

func (s *PlayStore) Yield(ctx context.Context, p PlayRecord) error {
	_, err := s.db.ExecContext(ctx, `UPDATE clusterplayback_plays SET deadline=0 WHERE kind=? AND session=? AND node=? AND boot=? AND epoch=? AND stopped=0`, p.Kind, p.ID, s.node, s.boot, p.Epoch)
	return err
}

func (s *PlayStore) Sweep(ctx context.Context) error {
	if s == nil || !s.participated.Load() || s.Leader == nil || !s.Leader() {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM clusterplayback_plays WHERE (kind,session) IN (SELECT kind,session FROM clusterplayback_plays WHERE expires<=`+now+` ORDER BY expires LIMIT 512) AND expires<=`+now)
	return err
}

// OnLoss wakes the broker's existing reconciliation loop. Never call
// broker code while holding the lease map lock.
func (s *PlayStore) OnLoss(wake func()) {
	s.mu.Lock()
	s.lost = wake
	s.mu.Unlock()
}

func (s *PlayStore) Lost(p PlayRecord) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.held[key{p.Kind, p.ID}].epoch != p.Epoch
}

func (s *PlayStore) Slow() bool { return s.slow.Load() }

// Readable is for already authorised media only. An ordinary piece takes
// no trip to PostgreSQL. After a freeze we must see the same epoch again,
// or have independent evidence that nobody can have taken it over.
func (s *PlayStore) Readable(ctx context.Context, p PlayRecord) bool {
	if !s.Owns(p) {
		return false
	}
	k := key{p.Kind, p.ID}
	s.mu.Lock()
	t := s.held[k]
	continuous := !s.frozen && time.Since(s.lastTick) < lease
	s.mu.Unlock()
	if t.epoch != p.Epoch {
		return false
	}
	// Missing SQL answers do not evict a film's owner: two servers holding a
	// film for a while cuts nothing. A channel's door must not go on numbering
	// a playlist it may have lost, so it has a limit unless nobody can take it.
	// A gap in the loop itself can mean that this boot was frozen during a handoff.
	live := p.Kind == "live"
	if time.Since(t.checked) < lease || continuous && (!live || time.Since(t.checked) < 6*time.Second) {
		return true
	}
	if s.CommonOutage != nil && s.CommonOutage() {
		return true
	}
	op, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	var ok bool
	err := s.db.QueryRowContext(op, `SELECT EXISTS(SELECT 1 FROM clusterplayback_plays WHERE kind=? AND session=? AND node=? AND boot=? AND epoch=? AND deadline>0 AND `+active+")", p.Kind, p.ID, s.node, s.boot, p.Epoch).Scan(&ok)
	if err != nil {
		// No answer is not an answer.
		return (!live || !s.enabled.Load()) && !s.Lost(p)
	}
	if !ok {
		s.mu.Lock()
		if current := s.held[k]; current.epoch == t.epoch && current.checked.Equal(t.checked) {
			delete(s.held, k)
		}
		wake := s.lost
		s.mu.Unlock()
		if wake != nil {
			wake()
		}
	}
	return ok && !s.Lost(p)
}

// Renew this boot's rows even after a missed deadline. PostgreSQL rechecks
// the owner after taking each lock. A deliberate release sets deadline zero.
// A failed batch is never evidence of lost ownership.
func (s *PlayStore) extend(ctx context.Context) (int, error) {
	start := time.Now()
	rows, err := s.db.QueryContext(ctx, `UPDATE clusterplayback_plays SET deadline=`+now+`+?,expires=`+now+`+? WHERE node=? AND boot=? AND deadline>0 AND `+active+` AND NOT EXISTS(SELECT 1 FROM cluster_nodes WHERE id=? AND incarnation<>?) RETURNING kind,session,epoch`, lease.Milliseconds(), idle.Milliseconds(), s.node, s.boot, s.node, s.boot)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	got := make(map[key]int64)
	for rows.Next() {
		var k key
		var epoch int64
		if err = rows.Scan(&k.kind, &k.id, &epoch); err != nil {
			return 0, err
		}
		got[k] = epoch
	}
	if err = rows.Err(); err != nil {
		return 0, err
	}
	s.mu.Lock()
	s.frozen = false
	var lost bool
	for k, t := range s.held {
		if !t.checked.Before(start) {
			continue
		}
		if got[k] != t.epoch {
			delete(s.held, k)
			lost = true
			continue
		}
		t.checked = start
		s.held[k] = t
	}
	wake := s.lost
	s.mu.Unlock()
	if lost && wake != nil {
		wake()
	}
	return len(got), nil
}

// One batched renewal per boot while it owns plays.
func (s *PlayStore) renew(p PlayRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.participated.Store(true)
	s.held[key{p.Kind, p.ID}] = ticket{epoch: p.Epoch, checked: time.Now(), newest: p, writer: &sync.Mutex{}}
	s.wake++
	if s.running || s.closed {
		return
	}
	s.running = true
	s.lastTick = time.Now()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		tick := time.NewTicker(lease / 4)
		defer tick.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-tick.C:
			}
			s.mu.Lock()
			if time.Since(s.lastTick) >= lease {
				s.frozen = true
			}
			s.lastTick = time.Now()
			w := s.wake
			s.mu.Unlock()
			op, cancel := context.WithTimeout(s.ctx, lease/2)
			n, err := s.extend(op)
			s.slow.Store(err != nil)
			cancel()
			if err == nil {
				s.writeUnsaved()
			}
			if err != nil || n > 0 {
				continue
			}
			s.mu.Lock()
			if w == s.wake {
				s.running = false
				s.mu.Unlock()
				return
			}
			s.mu.Unlock()
		}
	}()
}

// Wait covers an early request that beat lease expiry. A new renewal means
// the original owner is still serving and the caller should forward.
func (s *PlayStore) Wait(ctx context.Context, p PlayRecord) (PlayRecord, error) {
	if !p.Pending {
		return p, nil
	}
	// Use the database clock for the remaining duration and check again
	// once, without repeatedly decrypting or polling a play.
	select {
	case <-ctx.Done():
		return PlayRecord{}, ctx.Err()
	case <-time.After(min(lease, p.wait) + 5*time.Millisecond):
	}
	latest, err := s.Lookup(ctx, p.Kind, p.ID)
	if err != nil {
		return PlayRecord{}, err
	}
	if latest.Epoch != p.Epoch || latest.Version != p.Version {
		return PlayRecord{}, ErrDenied
	}
	return latest, nil
}

// Route defers to a live lease immediately. Only a failed transport costs
// the remainder of the lease. false,nil hands the request back for local
// authentication and (if needed) a fenced claim.
func (s *PlayStore) Route(ctx context.Context, kind, id string, forward func(string) error) (bool, error) {
	p, err := s.Lookup(ctx, kind, id)
	if errors.Is(err, core.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return s.RouteRecord(ctx, p, forward)
}

func (s *PlayStore) RouteRecord(ctx context.Context, p PlayRecord, forward func(string) error) (bool, error) {
	for p.Pending {
		if err := forward(p.Node); err != nil {
			// A different owner may already have won during the transport.
			current, e := s.Lookup(ctx, p.Kind, p.ID)
			if errors.Is(e, core.ErrNotFound) {
				return false, nil
			}
			if e != nil {
				return false, e
			}
			if current.Pending && current.Epoch == p.Epoch {
				select {
				case <-ctx.Done():
					return false, ctx.Err()
				case <-time.After(min(lease, current.wait) + 5*time.Millisecond):
				}
				current, e = s.Lookup(ctx, p.Kind, p.ID)
				if errors.Is(e, core.ErrNotFound) {
					return false, nil
				}
				if e != nil {
					return false, e
				}
				if current.Pending && current.Epoch == p.Epoch {
					return false, err
				}
			}
			p = current
			continue
		}
		return true, nil
	}
	return false, nil
}
