package keep

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func sighting(status RouteStatus) bool {
	return status == RoutePresent || status == RoutePending || status == RouteCached
}

// PutRoute records positive evidence, including from presence-only lists.
// Only a complete account read can advance the generation or count a miss.
func (s *Store) PutRoute(ctx context.Context, r Route) error {
	return s.putRoute(ctx, r, nil)
}

// Only a settlement that proved creation supplies a claim. A later sighting
// never replaces it or fills one in for an existing route.
func (s *Store) putRoute(ctx context.Context, r Route, claimID *string) error {
	if r.AccountFP == "" || r.ProviderID == "" || !sighting(r.Status) || r.Origin != OriginAdded && r.Origin != OriginMatched && r.Origin != OriginServed {
		return fmt.Errorf("keep: invalid route")
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		h, err := scanHold(tx.QueryRowContext(ctx, `UPDATE keep_holds SET name=name WHERE id=? RETURNING `+holdColumns, r.HoldID))
		if err != nil {
			return err
		}
		if _, err = rememberSelections(ctx, tx, h, []Selection{r.Selection}); err != nil {
			return err
		}
		selection, err := json.Marshal(r.Selection)
		if err != nil {
			return err
		}
		now, err := s.WithTx(tx).DatabaseTime(ctx)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO keep_routes(hold_id,provider_id,account_fp,item_id,selection,origin,status,seen_at,updated_at,claim_id,next_due) VALUES(?,?,?,?,?,?,?,?,?,?,NULL)
ON CONFLICT(hold_id,provider_id,account_fp,item_id) DO UPDATE SET
 origin=CASE WHEN keep_routes.origin='matched' THEN keep_routes.origin ELSE excluded.origin END,
 selection=CASE WHEN excluded.selection='{}' THEN keep_routes.selection ELSE excluded.selection END,
 next_due=CASE WHEN excluded.status='present' THEN keep_routes.next_due END,
 status=excluded.status,misses=0,first_miss_at=NULL,seen_at=excluded.seen_at,updated_at=excluded.updated_at`, r.HoldID, r.ProviderID, r.AccountFP, r.ItemID, string(selection), r.Origin, r.Status, ms(r.SeenAt), ms(now), claimID)
		if err != nil || h.Protocol != "torrent" {
			return err
		}
		return s.WithTx(tx).trackHold(ctx, h.ID, now)
	})
}

// ReadStart captures the generation and database time before fetching an inventory.
type ReadStart struct {
	provider, fp string
	generation   int64
	at           time.Time
}

func (s *Store) StartRead(ctx context.Context, provider, fp string) (ReadStart, error) {
	if provider == "" || fp == "" {
		return ReadStart{}, fmt.Errorf("keep: missing account")
	}
	a, err := s.AccountRead(ctx, provider, fp)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return ReadStart{}, err
	}
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return ReadStart{}, err
	}
	return ReadStart{provider, fp, a.Generation, at}, nil
}

// Listing contains identified torrent rows. Only the scheduled reader
// may set CanMiss, from the adapter's CanProveAbsence. Other sightings
// can break a pair of negatives but never complete one.
type Listing struct {
	Items     map[string]ListedCopy
	Uncertain map[string]bool // hashes with a queued or undecidable copy
	CanMiss   bool
	Current   func() bool
}

type ListedCopy struct {
	Hash   string
	Status RouteStatus // empty for an identified but unusable item
}

func trackedRoutesSQL(d store.Dialect) string {
	// Match Selection.Covers against the paths verified at binding.
	selected := `json_extract(r.selection,'$.all') OR b.file_path IN (SELECT value FROM json_each(r.selection,'$.paths'))`
	if d == store.Postgres {
		selected = `CAST(r.selection AS jsonb)->>'all'='true' OR jsonb_exists(CAST(r.selection AS jsonb)->'paths',b.file_path)`
	}
	return `SELECT r.provider_id,r.hold_id,r.item_id,h.content_key,r.status,r.updated_at,r.first_miss_at,r.gone_at,
 CASE WHEN ?=1 THEN NOT EXISTS(SELECT 1 FROM keep_bindings b WHERE b.hold_id=r.hold_id
 AND (b.file_path='' OR b.file_size<=0 OR NOT COALESCE((` + selected + `),FALSE))) ELSE FALSE END
 FROM keep_routes r JOIN keep_holds h ON h.id=r.hold_id
 WHERE r.account_fp=? AND r.next_due>0 AND r.item_id<>'' AND r.status IN ('present','gone')
 ORDER BY r.provider_id,r.hold_id,r.item_id`
}

type readRoute struct {
	provider, id, hash string
	hold, updated      int64
	status             RouteStatus
	first, gone        sql.NullInt64
	covers             bool
}

type readChanges struct {
	seen, reset, first, second []readRoute
	outage                     bool
}

// Count each hold once across all aliases. Missing holds include first
// negatives now and losses in the preceding day. Older losses fall out
// of both sets until the copy is seen again.
func (a ReadStart) changes(routes []readRoute, l Listing, now time.Time) readChanges {
	var c readChanges
	held, missing := map[int64]bool{}, map[int64]bool{}
	covered, listed := map[int64]bool{}, map[string]bool{}
	for _, item := range l.Items {
		listed[item.Hash] = true
	}
	for _, r := range routes {
		item := l.Items[r.id]
		if item.Hash == r.hash && item.Status == RoutePresent {
			covered[r.hold] = covered[r.hold] || r.covers
		}
	}
	for _, r := range routes {
		item, found := l.Items[r.id]
		_, known := covered[r.hold]
		recent := r.gone.Valid && r.gone.Int64 >= ms(now.Add(-24*time.Hour))
		if r.status == RoutePresent || recent || known {
			held[r.hold] = true
		}
		if recent {
			missing[r.hold] = true
		}
		if r.updated >= ms(a.at) {
			continue
		}
		switch {
		case found && item.Hash == r.hash && item.Status == RoutePresent:
			c.seen = append(c.seen, r)
		case r.status == RouteGone:
			continue
		case found || l.Uncertain[r.hash] || listed[r.hash] && !known:
			if r.first.Valid {
				c.reset = append(c.reset, r)
			}
		case l.CanMiss:
			missing[r.hold] = true
			if !r.first.Valid {
				c.first = append(c.first, r)
			} else if r.first.Int64 <= ms(a.at.Add(-accountInterval)) {
				c.second = append(c.second, r)
			}
		}
	}
	// A known copy of the same pack can select a different episode.
	for hold, covers := range covered {
		if covers {
			delete(missing, hold)
		}
	}
	n, m := len(held), len(missing)
	c.outage = n >= 10 && 4*m >= n || n < 10 && m >= 3 && 2*m >= n
	return c
}

// RecordSightings applies positive listings from other work. They can
// never supply a negative, regardless of walk coverage.
func (s *Store) RecordSightings(ctx context.Context, provider, fp string, at time.Time, l Listing) error {
	l.CanMiss = false
	return s.CompleteRead(ctx, ReadStart{provider: provider, fp: fp, at: at}, l)
}

// CompleteRead applies only to routes that predate the read. A sighting
// resets the first miss. Only complete walks may change the account freeze.
func (s *Store) CompleteRead(ctx context.Context, a ReadStart, l Listing) error {
	if a.at.IsZero() || l.Current == nil || !l.Current() {
		return ErrStale
	}
	for id, item := range l.Items {
		if id == "" || item.Hash == "" || item.Status != "" && item.Status != RoutePresent {
			return fmt.Errorf("keep: invalid sighting")
		}
	}
	var notice bool
	_, err := s.fenced(ctx, func(st *Store) (int64, error) {
		now, err := st.DatabaseTime(ctx)
		if err != nil {
			return 0, err
		}
		if l.CanMiss {
			if _, err = st.db.ExecContext(ctx, `INSERT INTO keep_account_reads(provider_id,account_fp,updated_at) VALUES(?,?,?) ON CONFLICT DO NOTHING`, a.provider, a.fp, ms(now)); err != nil {
				return 0, err
			}
			if err = changed(st.db.ExecContext(ctx, `UPDATE keep_account_reads SET generation=generation+1,previous_complete_at=complete_at,complete_at=?,attempted_at=?,items=?,updated_at=? WHERE provider_id=? AND account_fp=? AND generation=?`, ms(now), ms(a.at), len(l.Items), ms(now), a.provider, a.fp, a.generation)); err != nil {
				return 0, err
			}
		}
		rows, err := st.db.QueryContext(ctx, trackedRoutesSQL(store.DialectOf(st.pool)), store.BoolInt(l.CanMiss), a.fp)
		if err != nil {
			return 0, err
		}
		defer rows.Close()
		var routes []readRoute
		for rows.Next() {
			var r readRoute
			if err = rows.Scan(&r.provider, &r.hold, &r.id, &r.hash, &r.status, &r.updated, &r.first, &r.gone, &r.covers); err != nil {
				return 0, err
			}
			// Above the inventory bound retain only further exact
			// sightings. These are bounded by the listing itself, one
			// route per (provider, account, hash, item).
			if len(routes) >= 16000 {
				l.CanMiss = false
				item := l.Items[r.id]
				if r.provider != a.provider || item.Hash != r.hash || item.Status != RoutePresent {
					continue
				}
			}
			routes = append(routes, r)
		}
		if err = rows.Err(); err != nil {
			return 0, err
		}
		c := a.changes(routes, l, now)
		notice, err = st.applyRead(ctx, a, c, now, l.CanMiss)
		if err == nil && !l.Current() {
			return 0, ErrStale
		}
		return 0, err
	})
	if err == nil && notice {
		slog.Warn("keep: account losses frozen", "provider", a.provider)
	}
	return err
}

const (
	missingRoutes = "account_fp=? AND next_due>0 AND status='present' AND first_miss_at IS NOT NULL"
	markGone      = "misses=2,status='gone',gone_at=?"
)

func (s *Store) applyRead(ctx context.Context, a ReadStart, c readChanges, now time.Time, complete bool) (bool, error) {
	// An outage blocks every second miss. Record it once, on the first
	// proposed loss. Recovery discards the whole account's negative run,
	// including misses on this reading.
	var notice bool
	if c.outage && len(c.second) > 0 {
		err := changed(s.db.ExecContext(ctx, `INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES(?,?) ON CONFLICT DO NOTHING`, a.fp, ms(now)))
		if err != nil && err != ErrStale {
			return false, err
		}
		notice = err == nil
		c.second = nil
	} else if complete && !c.outage {
		err := changed(s.db.ExecContext(ctx, `DELETE FROM keep_account_freezes WHERE account_fp=?`, a.fp))
		if err != nil && err != ErrStale {
			return false, err
		}
		if err == nil {
			if _, err = s.db.ExecContext(ctx, `UPDATE keep_routes SET misses=0,first_miss_at=NULL WHERE `+missingRoutes, a.fp); err != nil {
				return false, err
			}
			c.first, c.second = nil, nil
		}
	}
	write := func(group []readRoute, set string, args ...any) error {
		for batch := range store.Chunks(group, 300) {
			keys := strings.TrimSuffix(strings.Repeat("(?,CAST(? AS BIGINT),?),", len(batch)), ",")
			query := `UPDATE keep_routes SET ` + set + `,updated_at=?
 WHERE account_fp=? AND next_due>0 AND updated_at<?
 AND (provider_id,hold_id,item_id) IN (VALUES ` + keys + ")"
			values := append(args, ms(now), a.fp, ms(a.at))
			for _, r := range batch {
				values = append(values, r.provider, r.hold, r.id)
			}
			if _, err := s.db.ExecContext(ctx, query, values...); err != nil {
				return err
			}
		}
		return nil
	}
	set := "status='present',misses=0,first_miss_at=NULL,seen_at=?"
	args := []any{ms(now)}
	if complete {
		set += ",seen_generation=CASE WHEN provider_id=? THEN ? ELSE seen_generation END"
		args = append(args, a.provider, a.generation+1)
	}
	if err := write(c.seen, set, args...); err != nil {
		return false, err
	}
	if err := write(c.reset, "misses=0,first_miss_at=NULL"); err != nil {
		return false, err
	}
	if err := write(c.first, "misses=1,first_miss_at=?", ms(now)); err != nil {
		return false, err
	}
	return notice, write(c.second, markGone, ms(now))
}
