package sessions

import (
	"context"
	"database/sql"
	"log/slog"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

const decisionDBTimeout = 5 * time.Second

// DecisionArms owns per-player decision authorization and, in a cluster, its
// publication to the peers. db is the cluster's shared database, or nil on a
// standalone server: there no other process ever reads an arm, so arms live
// in memory only. The host cancels ctx and
// joins wg before clearing its durable rows on shutdown.
type DecisionArms struct {
	ctx                context.Context
	db                 *sql.DB
	now                func() time.Time
	node               string
	log                *slog.Logger
	wg                 *sync.WaitGroup
	mu                 sync.Mutex
	decisionArms       map[string]decisionArm
	decisionWriterOnce sync.Once
	decisionWriter     chan decisionArmWrite
}

func NewDecisionArms(ctx context.Context, db *sql.DB, now func() time.Time, node string, log *slog.Logger, wg *sync.WaitGroup) *DecisionArms {
	return &DecisionArms{ctx: ctx, db: db, now: now, node: node, log: log, wg: wg}
}

func (s *DecisionArms) Expire(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, arm := range s.decisionArms {
		if now.Sub(arm.at) > 3*time.Minute {
			delete(s.decisionArms, id)
		}
	}
}

func init() {
	store.Register("plex_decision_arms", 1, `CREATE TABLE plex_decision_arms(user_id BIGINT NOT NULL,client_id TEXT NOT NULL,session_id TEXT NOT NULL,title_key BIGINT NOT NULL,expires BIGINT NOT NULL,PRIMARY KEY(user_id,client_id,session_id,title_key)); CREATE INDEX plex_decision_arms_expiry ON plex_decision_arms(expires);`)
	store.Register("plex_decision_arms", 2, `ALTER TABLE plex_decision_arms ADD COLUMN node_id TEXT NOT NULL DEFAULT ''; CREATE INDEX plex_decision_arms_node ON plex_decision_arms(node_id);`)
	store.Register("plex_decision_arms", 3, `ALTER TABLE plex_decision_arms ADD COLUMN active INTEGER NOT NULL DEFAULT 1;`)
	store.Register("plex_decision_arms", 4, `ALTER TABLE plex_decision_arms ADD COLUMN generation TEXT NOT NULL DEFAULT '';`)
	store.RegisterViewerTable("plex_decision_arms", "plex_decision_arms", "user_id", store.ViewerMergeDrop)
}

type decisionArm struct {
	user            int64
	client, session string
	items           map[core.RatingKey]bool
	generations     map[core.RatingKey]string
	negotiating     map[core.RatingKey]bool
	at              time.Time
}

// The public player session owns its decision state; the encoder's session=
// value is an independent delivery handle and cannot authorize another player.
func (s *DecisionArms) Arm(pr DecisionOwner, key core.RatingKey) {
	if pr.ID == "" || key == 0 {
		return
	}
	s.mu.Lock()
	if s.decisionArms == nil {
		s.decisionArms = make(map[string]decisionArm)
	}
	id := pr.ID
	a := s.decisionArms[id]
	if a.items == nil {
		a.items = make(map[core.RatingKey]bool)
	}
	if pr.Probe && pr.Negotiating && a.items[key] {
		s.mu.Unlock()
		return
	}
	a.user, a.client, a.session = pr.UserID, pr.ClientID, pr.SessionID
	wasActive := a.items[key]
	a.items[key] = true
	if a.generations == nil {
		a.generations = make(map[core.RatingKey]string)
	}
	if a.negotiating == nil {
		a.negotiating = make(map[core.RatingKey]bool)
	}
	if pr.Negotiating && (a.generations[key] != pr.Generation || !wasActive || a.negotiating[key]) {
		a.negotiating[key] = true
	} else {
		delete(a.negotiating, key)
	}
	a.generations[key] = pr.Generation
	a.at = s.now()
	s.decisionArms[id] = a
	s.mu.Unlock()
	if pr.Probe || pr.Negotiating {
		// A HEAD skips immediate arm publication. Refresh shares it with peers.
		return
	}
	s.persistDecisionChange(pr, key, false, false)
}

// Promote publishes a local decision when an authenticated start uses it.
func (s *DecisionArms) Promote(pr DecisionOwner, key core.RatingKey) {
	s.mu.Lock()
	a := s.decisionArms[pr.ID]
	pending := a.items[key] && a.negotiating[key] && s.now().Sub(a.at) <= 3*time.Minute &&
		(pr.Generation == "" || pr.Generation == a.generations[key])
	if pending {
		delete(a.negotiating, key)
		pr.Generation = a.generations[key]
	}
	s.mu.Unlock()
	if pending {
		s.persistDecisionChange(pr, key, false, false)
	}
}

func (s *DecisionArms) Armed(pr DecisionOwner, key core.RatingKey) bool {
	if pr.ID == "" {
		return false
	}
	id := pr.ID
	s.mu.Lock()
	a, ok := s.decisionArms[id]
	var pending bool
	if ok && s.now().Sub(a.at) <= 3*time.Minute {
		active, known := a.items[key]
		armed := key == 0 || active
		pending = armed && (key == 0 || a.negotiating[key])
		if armed {
			a.at = s.now()
			s.decisionArms[id] = a
		}
		if s.db == nil && (key == 0 || known) {
			s.mu.Unlock()
			return armed
		}
	}
	s.mu.Unlock()
	if s.db == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(s.ctx, decisionDBTimeout)
	defer cancel()
	query := ` FROM plex_decision_arms WHERE user_id=? AND client_id=? AND session_id=? AND expires>=?`
	args := []any{pr.UserID, pr.ClientID, pr.SessionID, s.now().UnixMilli()}
	if key != 0 {
		query = `SELECT active` + query + ` AND title_key=?`
		args = append(args, key)
	} else {
		query = `SELECT 1` + query
	}
	query += ` LIMIT 1`
	var found int
	err := s.db.QueryRowContext(ctx, query, args...).Scan(&found)
	return err == nil && found == 1 || err == sql.ErrNoRows && pending
}

// Current distinguishes delivery generations inside the same public player.
// A client that omits session= supplies no generation to compare. The durable
// row is authoritative across nodes, just as it is for Armed.
func (s *DecisionArms) Current(pr DecisionOwner, key core.RatingKey) bool {
	if pr.Generation == "" {
		return true
	}
	s.mu.Lock()
	a, local := s.decisionArms[pr.ID]
	local = local && s.now().Sub(a.at) <= 3*time.Minute
	localGeneration := a.generations[key]
	negotiating := local && a.negotiating[key]
	s.mu.Unlock()
	if negotiating && localGeneration != "" {
		return localGeneration == pr.Generation
	}
	if s.db != nil {
		ctx, cancel := context.WithTimeout(s.ctx, decisionDBTimeout)
		defer cancel()
		var generation string
		err := s.db.QueryRowContext(ctx, `SELECT generation FROM plex_decision_arms WHERE user_id=? AND client_id=? AND session_id=? AND title_key=? AND expires>=?`, pr.UserID, pr.ClientID, pr.SessionID, key, s.now().UnixMilli()).Scan(&generation)
		return err == sql.ErrNoRows || err == nil && (generation == "" || generation == pr.Generation)
	}
	return !local || localGeneration == "" || localGeneration == pr.Generation
}

// Stopped reports whether this delivery generation of the title was ended by
// the player's own stop. A start carrying that generation is a stale request
// from a finished playback, not a new one: it must not reopen it. Without a
// generation there is nothing to compare, so nothing is stale.
func (s *DecisionArms) Stopped(pr DecisionOwner, key core.RatingKey) bool {
	if pr.ID == "" || pr.Generation == "" || key == 0 {
		return false
	}
	if s.db != nil {
		ctx, cancel := context.WithTimeout(s.ctx, decisionDBTimeout)
		defer cancel()
		var found int
		return s.db.QueryRowContext(ctx, `SELECT 1 FROM plex_decision_arms WHERE user_id=? AND client_id=? AND session_id=? AND title_key=? AND active=0 AND generation=? AND expires>=? LIMIT 1`, pr.UserID, pr.ClientID, pr.SessionID, key, pr.Generation, s.now().UnixMilli()).Scan(&found) == nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.decisionArms[pr.ID]
	if !ok || s.now().Sub(a.at) > 3*time.Minute {
		return false
	}
	active, seen := a.items[key]
	return seen && !active && a.generations[key] == pr.Generation
}

// Stopping one item clears its start/bandwidth authorization while retaining
// the session's history of having made a decision.
func (s *DecisionArms) Disarm(pr DecisionOwner, key core.RatingKey) {
	if pr.ID == "" {
		return
	}
	id := pr.ID
	s.mu.Lock()
	var pending bool
	if a, ok := s.decisionArms[id]; ok {
		if _, seen := a.items[key]; seen && (pr.Generation == "" || a.generations[key] == "" || a.generations[key] == pr.Generation) {
			a.items[key] = false
			pending = a.negotiating[key]
			if pending {
				pr.Generation = a.generations[key]
				delete(a.negotiating, key)
			}
			s.decisionArms[id] = a
		}
	}
	s.mu.Unlock()
	s.persistDecisionChange(pr, key, true, pending)
}

type decisionArmWrite struct {
	disarm          bool
	pendingStop     bool
	user            int64
	client, session string
	generation      string
	key             core.RatingKey
	expires         int64
	done            chan struct{}
}

// Shared runtimes acknowledge publication before the request returns, so
// another node can serve the start without relying on this process's memory.
func (s *DecisionArms) persistDecisionChange(pr DecisionOwner, key core.RatingKey, disarm, pendingStop bool) {
	if s.db == nil {
		return
	}
	s.decisionWriterOnce.Do(func() {
		s.decisionWriter = make(chan decisionArmWrite, 64)
		s.wg.Add(1)
		go func() { defer s.wg.Done(); s.writeDecisionArms() }()
	})
	cmd := decisionArmWrite{disarm: disarm, pendingStop: pendingStop, user: pr.UserID, client: pr.ClientID, session: pr.SessionID, generation: pr.Generation, key: key, expires: s.now().Add(3 * time.Minute).UnixMilli(), done: make(chan struct{})}
	select {
	case s.decisionWriter <- cmd:
	case <-s.ctx.Done():
		return
	}
	select {
	case <-cmd.done:
	case <-s.ctx.Done():
	}
}

func (s *DecisionArms) writeDecisionArms() {
	for {
		select {
		case <-s.ctx.Done():
			return
		case first := <-s.decisionWriter:
			batch := []decisionArmWrite{first}
		drain:
			for len(batch) < 64 {
				select {
				case cmd := <-s.decisionWriter:
					batch = append(batch, cmd)
				default:
					break drain
				}
			}
			ctx, cancel := context.WithTimeout(s.ctx, decisionDBTimeout)
			tx, err := s.db.BeginTx(ctx, nil)
			if err == nil {
				for _, cmd := range batch {
					if cmd.pendingStop {
						_, err = tx.ExecContext(ctx, `INSERT INTO plex_decision_arms(user_id,client_id,session_id,title_key,expires,node_id,active,generation) VALUES(?,?,?,?,?,?,0,?) ON CONFLICT(user_id,client_id,session_id,title_key) DO UPDATE SET active=0 WHERE plex_decision_arms.generation=excluded.generation OR plex_decision_arms.generation=''`, cmd.user, cmd.client, cmd.session, cmd.key, cmd.expires, s.node, cmd.generation)
						if err != nil {
							break
						}
						continue
					}
					if cmd.disarm {
						query := `UPDATE plex_decision_arms SET active=0 WHERE user_id=? AND client_id=? AND session_id=? AND title_key=?`
						args := []any{cmd.user, cmd.client, cmd.session, cmd.key}
						if cmd.generation != "" {
							query += ` AND (generation=? OR generation='')`
							args = append(args, cmd.generation)
						}
						_, err = tx.ExecContext(ctx, query, args...)
						if err != nil {
							break
						}
						continue
					}
					_, err = tx.ExecContext(ctx, `INSERT INTO plex_decision_arms(user_id,client_id,session_id,title_key,expires,node_id,active,generation) VALUES(?,?,?,?,?,?,1,?) ON CONFLICT(user_id,client_id,session_id,title_key) DO UPDATE SET active=1,generation=excluded.generation,expires=CASE WHEN plex_decision_arms.expires>excluded.expires THEN plex_decision_arms.expires ELSE excluded.expires END,node_id=CASE WHEN plex_decision_arms.expires>excluded.expires THEN plex_decision_arms.node_id ELSE excluded.node_id END`, cmd.user, cmd.client, cmd.session, cmd.key, cmd.expires, s.node, cmd.generation)
					if err != nil {
						break
					}
				}
				// All readers check expiry. The session janitors prune
				// those rows independently of publishing a decision.
				if err == nil {
					err = tx.Commit()
				} else {
					_ = tx.Rollback()
				}
			}
			cancel()
			if err != nil {
				s.log.Warn("persist playback decision arms", "err", err)
			}
			for _, cmd := range batch {
				close(cmd.done)
			}
		}
	}
}

// The session janitor refreshes live arms and removes expired durable entries.
func (s *DecisionArms) Refresh(now time.Time) {
	if s.db == nil {
		return
	}
	s.mu.Lock()
	rows := make([]decisionArmWrite, 0, len(s.decisionArms))
	for _, arm := range s.decisionArms {
		if now.Sub(arm.at) > 3*time.Minute {
			continue
		}
		for key, active := range arm.items {
			if arm.negotiating[key] {
				continue
			}
			rows = append(rows, decisionArmWrite{disarm: !active, user: arm.user, client: arm.client, session: arm.session, generation: arm.generations[key], key: key, expires: arm.at.Add(3 * time.Minute).UnixMilli()})
		}
	}
	s.mu.Unlock()
	if len(rows) == 0 {
		// Nothing live to extend. Expired rows are invisible to every
		// read (expires>=now) and the broker's prune removes them, so an
		// idle cluster node begins no transaction here.
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, decisionDBTimeout)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return
	}
	defer tx.Rollback()
	for _, row := range rows {
		active := 1
		if row.disarm {
			active = 0
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO plex_decision_arms(user_id,client_id,session_id,title_key,expires,node_id,active,generation) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(user_id,client_id,session_id,title_key) DO UPDATE SET expires=CASE WHEN plex_decision_arms.expires>excluded.expires THEN plex_decision_arms.expires ELSE excluded.expires END,node_id=CASE WHEN plex_decision_arms.expires>excluded.expires THEN plex_decision_arms.node_id ELSE excluded.node_id END WHERE plex_decision_arms.generation=excluded.generation`, row.user, row.client, row.session, row.key, row.expires, s.node, active, row.generation); err != nil {
			return
		}
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM plex_decision_arms WHERE expires<?`, now.UnixMilli()); err != nil {
		return
	}
	if err = tx.Commit(); err != nil {
		s.log.Warn("refresh playback decision arms", "err", err)
		return
	}
}

func (s *DecisionArms) ClearOwn() {
	if s.db == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), decisionDBTimeout)
	defer cancel()
	// A node that published nothing has nothing to clear: look before
	// deleting, so starting or stopping an idle node writes nothing.
	var own int
	if err := s.db.QueryRowContext(ctx, `SELECT 1 FROM plex_decision_arms WHERE node_id=? LIMIT 1`, s.node).Scan(&own); err != nil {
		if err != sql.ErrNoRows {
			s.log.Warn("clear playback decision arms", "err", err)
		}
		return
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM plex_decision_arms WHERE node_id=?`, s.node); err != nil {
		s.log.Warn("clear playback decision arms", "err", err)
	}
}

type DecisionOwner = frontend.DecisionOwner
