package availability

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("availability", 14, `
CREATE TABLE availability_feed_generation_sources (
 source_id TEXT NOT NULL, previous TEXT NOT NULL, current_generation TEXT NOT NULL,
 PRIMARY KEY(source_id,previous,current_generation)
);`)
	store.Register("availability", 15, `
CREATE TABLE availability_home_policy_aliases (
 current_policy TEXT PRIMARY KEY, previous_policy TEXT NOT NULL
);`)
}

// MigrateFeedGenerations commits each source independently so a source whose
// configuration is unavailable can be retried on the next start.
func MigrateFeedGenerations(ctx context.Context, db *sql.DB, upgrades []newznab.FeedGenerationUpgrade) error {
	var failures []error
	for _, u := range upgrades {
		if err := migrateFeedGeneration(ctx, db, u); err != nil {
			failures = append(failures, fmt.Errorf("source %s: %w", u.SourceID, err))
		}
	}
	return errors.Join(failures...)
}

var errFeedGenerationMigrated = errors.New("availability feed generation changed during the upgrade")

func legacyFeedWrite(f core.ReleaseFeed) bool {
	return f.Generation != "" && (f.Generation == f.LegacyGeneration || f.Generation == f.FirstResultGeneration)
}

// A retiring worker can finish a fetch after the new generation is published.
// Coordinate those old writes with the rekey even when the worker is on
// another node. Current-format writes never need this lock.
func (s *Service) guardLegacyFeedWrite(ctx context.Context, tx *sql.Tx, f core.ReleaseFeed) error {
	if !legacyFeedWrite(f) {
		return nil
	}
	if store.DialectOf(s.db) == store.Postgres {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(CAST(? AS BIGINT))`, store.AvailabilityFeedUpgradeLock); err != nil {
			return err
		}
	}
	var migrated bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM availability_feed_generation_sources WHERE source_id=?)`, f.ID).Scan(&migrated)
	if err == nil && migrated {
		return errFeedGenerationMigrated
	}
	return err
}

func migrateFeedGeneration(ctx context.Context, db *sql.DB, u newznab.FeedGenerationUpgrade) error {
	postgres := store.DialectOf(db) == store.Postgres
	if postgres {
		var done bool
		err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM availability_feed_generation_sources
WHERE source_id=? AND previous=? AND current_generation=?)`, u.SourceID, u.Previous, u.Current).Scan(&done)
		if err != nil || done {
			return err
		}
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if postgres {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(CAST(? AS BIGINT))`, store.AvailabilityFeedUpgradeLock); err != nil {
			return err
		}
	}

	// A peer may have committed after the preflight read.
	res, err := tx.ExecContext(ctx, `INSERT INTO availability_feed_generation_sources(source_id,previous,current_generation) VALUES(?,?,?)
ON CONFLICT(source_id,previous,current_generation) DO NOTHING`, u.SourceID, u.Previous, u.Current)
	if err != nil {
		return err
	}
	claimed, err := res.RowsAffected()
	if err != nil || claimed == 0 {
		return err
	}
	for _, table := range []string{"availability_feeds", "availability_releases", "availability_feed_items"} {
		if _, err := tx.ExecContext(ctx, `UPDATE `+table+` SET generation=? WHERE source_id=? AND generation=?`, u.Current, u.SourceID, u.Previous); err != nil {
			return fmt.Errorf("rekey %s: %w", table, err)
		}
	}
	// The generation is part of the match key. Keep a single copy if a
	// match already exists under the destination generation.
	if _, err := tx.ExecContext(ctx, `INSERT INTO availability_feed_matches(source_id,generation,release_id,rating_key)
SELECT source_id,?,release_id,rating_key FROM availability_feed_matches WHERE source_id=? AND generation=?
ON CONFLICT(source_id,generation,release_id,rating_key) DO NOTHING`, u.Current, u.SourceID, u.Previous); err != nil {
		return fmt.Errorf("copy feed matches: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM availability_feed_matches WHERE source_id=? AND generation=?`, u.SourceID, u.Previous); err != nil {
		return fmt.Errorf("remove rekeyed feed matches: %w", err)
	}

	return tx.Commit()
}

func FeedPolicyMigrated(ctx context.Context, db *sql.DB) (bool, error) {
	return hasFeedUpgradeMarker(ctx, db, store.AvailabilityPolicyVersion)
}

func FirstResultFingerprintsActive(ctx context.Context, db *sql.DB) (bool, error) {
	return hasFeedUpgradeMarker(ctx, db, 1)
}

func hasFeedUpgradeMarker(ctx context.Context, db *sql.DB, version int) (bool, error) {
	var done bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM availability_feed_generation_upgrades WHERE version=?)`, version).Scan(&done)
	return done, err
}

// gatePiece is how many marks of the gate one short transaction copies.
const gatePiece = 500

// copyGateSQL copies what the gate holds under one policy, between two titles, to
// another. What was decided there later stays.
const copyGateSQL = `INSERT INTO availability_gate(policy,rating_key,first_playable_at,source_id,updated_at,closed)
SELECT ?,own.rating_key,own.first_playable_at,own.source_id,own.updated_at,own.closed FROM availability_gate own
WHERE own.policy=? AND own.rating_key>? AND own.rating_key<=? AND own.updated_at>=? AND NOT EXISTS (SELECT 1 FROM availability_gate copied
 WHERE copied.policy=? AND copied.rating_key=own.rating_key AND copied.updated_at>=own.updated_at)
ON CONFLICT(policy,rating_key) DO UPDATE SET first_playable_at=excluded.first_playable_at,source_id=excluded.source_id,updated_at=excluded.updated_at,closed=excluded.closed`

// copyGate copies what the gate decided since then.
func copyGate(ctx context.Context, db *sql.DB, from, to string, since int64) error {
	for after := int64(-1); ; {
		var last sql.NullInt64
		if err := db.QueryRowContext(ctx, `SELECT MAX(rating_key) FROM (SELECT rating_key FROM availability_gate WHERE policy=? AND rating_key>? AND updated_at>=? ORDER BY rating_key LIMIT ?) piece`, from, after, since, gatePiece).Scan(&last); err != nil || !last.Valid {
			return err
		}
		started := time.Now()
		if _, err := db.ExecContext(ctx, copyGateSQL, to, from, after, last.Int64, since, to); err != nil {
			return err
		}
		if err := restAfter(ctx, started); err != nil {
			return err
		}
		after = last.Int64
	}
}

// GateCopy is a copied gate: which one, and since when it can have changed.
type GateCopy struct {
	from, to string
	since    int64
}

// ErrGateNotCopied asks for CopyGate with these settings and sources first.
var ErrGateNotCopied = errors.New("availability gate not copied")

// gateClocks is how far the clocks of two servers may be apart.
const gateClocks = 10 * time.Minute

func gatesOf(cfg config.Config, feeds []core.ReleaseFeed) (from, to string) {
	usenet, torrent := settingsUsable(cfg, ""), settingsUsable(cfg, core.ProtocolTorrent)
	return legacyGatePolicy(legacySettingsPolicy(cfg), usenet, torrent, feeds, cfg.Availability.IndexerIDs),
		computeGatePolicy(settingsPolicy(cfg), usenet, torrent, feeds, cfg.Availability.IndexerIDs)
}

// CopyGate copies the gate for MigrateFeedPolicy, in pieces. It takes a while on a
// large library and needs no lock: repeating it, on another server too, does no harm.
// The earlier gate stays for carry-over and rolling peers. Closures are copied as well
// as openings, including gates without evidence rows.
func CopyGate(ctx context.Context, db *sql.DB, cfg config.Config, feeds []core.ReleaseFeed) (GateCopy, error) {
	c := GateCopy{since: time.Now().Add(-gateClocks).Unix()}
	c.from, c.to = gatesOf(cfg, feeds)
	if err := copyGate(ctx, db, c.from, c.to, 0); err != nil {
		return GateCopy{}, fmt.Errorf("copy gate: %w", err)
	}
	return c, nil
}

// MigrateFeedPolicy publishes the new policy for the cluster, once the gate has been
// copied. carryStamps moves the copies' stamps in pieces after it.
// The caller must supply the complete source inventory for the legacy gate.
func MigrateFeedPolicy(ctx context.Context, db *sql.DB, cfg config.Config, feeds []core.ReleaseFeed, copied GateCopy) error {
	if done, err := FeedPolicyMigrated(ctx, db); err != nil || done {
		return err
	}
	previousGate, current := gatesOf(cfg, feeds)
	if copied.from != previousGate || copied.to != current {
		return ErrGateNotCopied
	}
	previousPolicy := legacySettingsPolicy(cfg)
	if err := copyGate(ctx, db, previousGate, current, copied.since); err != nil {
		return fmt.Errorf("copy gate: %w", err)
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if store.DialectOf(db) == store.Postgres {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(CAST(? AS BIGINT))`, store.AvailabilityFeedUpgradeLock); err != nil {
			return err
		}
	}

	res, err := tx.ExecContext(ctx, `INSERT INTO availability_feed_generation_upgrades(version) VALUES(?) ON CONFLICT(version) DO NOTHING`, store.AvailabilityPolicyVersion)
	if err != nil {
		return err
	}
	claimed, err := res.RowsAffected()
	if err != nil || claimed == 0 {
		return err
	}

	// Home can still encounter legacy-stamped evidence after the switch.
	// Bind it to the exact settings and source inventory at cutover.
	if _, err := tx.ExecContext(ctx, `INSERT INTO availability_home_policy_aliases(current_policy,previous_policy)
VALUES(?,?)`, current, previousPolicy); err != nil {
		return fmt.Errorf("record previous Home policy: %w", err)
	}
	for _, query := range []string{
		`INSERT INTO availability_gate_policy(policy,seeded_at)
SELECT ?,seeded_at FROM availability_gate_policy WHERE policy=?
ON CONFLICT(policy) DO NOTHING`,
		`INSERT INTO availability_gate_seed(policy,cursor_key,scanned,admitted)
SELECT ?,cursor_key,scanned,admitted FROM availability_gate_seed WHERE policy=?
ON CONFLICT(policy) DO NOTHING`,
	} {
		if _, err := tx.ExecContext(ctx, query, current, previousGate); err != nil {
			return fmt.Errorf("relabel gate policy: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// What the gate decided while it was copied. Without it, after a stop just here,
	// such a title counts as one carried over: visible until it is judged again.
	return copyGate(ctx, db, previousGate, current, copied.since)
}

func (s *Service) beginPolicyWrite(ctx context.Context, policy string) (*sql.Tx, func(), error) {
	tx, finish, err := store.BeginJoinedTx(ctx, s.db)
	if err != nil {
		return nil, nil, err
	}
	if err := store.GuardAvailabilityPolicyWrite(ctx, s.db, tx, policy); err != nil {
		finish()
		return nil, nil, err
	}
	return tx, finish, nil
}

func (s *Service) execPolicyWrite(ctx context.Context, policy, query string, args ...any) (sql.Result, error) {
	if !store.NeedsAvailabilityPolicyFence(s.db, policy) {
		return s.db.ExecContext(ctx, query, args...)
	}
	tx, finish, err := s.beginPolicyWrite(ctx, policy)
	if err != nil {
		return nil, err
	}
	defer finish()
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return res, tx.Commit()
}
