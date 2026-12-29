package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// Retired is something that earlier versions built and this one no longer has. Those
// versions were betas: people go back to one, and forward again.
//
// This version neither knows the steps that built it nor claims to have done them, so an
// earlier one that opens a database without it builds it all. And it goes as a whole: on
// SQLite after the server listens, in one transaction the triggers that keep it, its
// tables with their indexes and the records of its steps. The tables and indexes only get
// other names in it, so it is short whatever their size. What is slow comes after it, on
// what no version knows any more. Every start looks whether there is something to take out.
type Retired struct {
	Tables []string
	// Steps built it: whole components, or single steps as "component/version".
	Steps []string
	// Heirs are the components that have its work now, for a backup with those steps.
	Heirs []string
	// SQLite and Postgres are run before the tables go, and must also run where nothing of
	// it is there. On PostgreSQL it drops the triggers and their functions; on SQLite every
	// trigger that names a table goes by itself.
	SQLite, Postgres string
	// AtOnce is for triggers that this version can't run, because they call functions it
	// no longer has: on SQLite it is all taken out before the first step of an upgrade.
	AtOnce bool
}

var retirements []Retired

// RegisterRetired adds something to take out. Call it from init.
func RegisterRetired(r Retired) {
	regMu.Lock()
	retirements = append(retirements, r)
	regMu.Unlock()
	for _, table := range r.Tables {
		RegisterRetiredTable(table)
	}
	for _, step := range r.Steps {
		if !strings.Contains(step, "/") {
			RegisterRetiredComponent(step, r.Heirs...)
		}
	}
}

func allRetired() []Retired {
	regMu.Lock()
	defer regMu.Unlock()
	return slices.Clone(retirements)
}

// retiredStep reports whether a recorded step belongs to something retired.
func retiredStep(component string, version int) bool {
	return slices.ContainsFunc(allRetired(), func(r Retired) bool {
		return slices.Contains(r.Steps, fmt.Sprintf("%s/%d", component, version))
	})
}

func (r Retired) steps() (where string, args []any) {
	var of []string
	for _, step := range r.Steps {
		component, version, one := strings.Cut(step, "/")
		args = append(args, component)
		if !one {
			of = append(of, "component=?")
			continue
		}
		of, args = append(of, "component=? AND version=CAST(? AS INTEGER)"), append(args, version)
	}
	return "(" + strings.Join(of, " OR ") + ")", args
}

// there reports whether a table of it or the record of a step is left.
func (r Retired) there(ctx context.Context, q queryer, d Dialect) (bool, error) {
	for _, table := range r.Tables {
		var exists bool
		var err error
		if d == SQLite {
			exists, err = sqliteTableExists(ctx, q, table)
		} else {
			err = q.QueryRowContext(ctx, `SELECT to_regclass(?) IS NOT NULL`, table).Scan(&exists)
		}
		if err != nil || exists {
			return exists, err
		}
	}
	where, args := r.steps()
	var n int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE `+where, args...).Scan(&n)
	return n != 0, err
}

// take takes out all of it in tx.
func (r Retired) take(ctx context.Context, tx *sql.Tx, d Dialect) error {
	if err := r.stop(ctx, tx, d); err != nil {
		return err
	}
	for _, table := range r.Tables {
		if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS `+quoteIdent(table)); err != nil {
			return err
		}
	}
	return nil
}

// stop takes out everything but the tables.
func (r Retired) stop(ctx context.Context, tx *sql.Tx, d Dialect) error {
	script := r.Postgres
	if d == SQLite {
		script = r.SQLite
		for _, table := range r.Tables {
			triggers, err := triggersNaming(ctx, tx, table)
			if err != nil {
				return err
			}
			for _, name := range triggers {
				if _, err := tx.ExecContext(ctx, `DROP TRIGGER main.`+quoteIdent(name)); err != nil {
					return err
				}
			}
		}
	}
	if script != "" {
		if _, err := tx.ExecContext(ctx, script); err != nil {
			return err
		}
	}
	where, args := r.steps()
	for _, table := range []string{"schema_migrations", "schema_migration_progress"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE `+where, args...); err != nil {
			return err
		}
	}
	return nil
}

func triggersNaming(ctx context.Context, q queryer, table string) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT name FROM main.sqlite_schema WHERE type='trigger' AND instr(lower(sql),lower(?))>0`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

func init() { RegisterOnlineSource("retired tables", resumeRetired) }

// resumeRetired queues what is still to be taken out of a SQLite database.
func resumeRetired(ctx context.Context, db *sql.DB) error {
	if DialectOf(db) != SQLite {
		return nil
	}
	for _, r := range allRetired() {
		if there, err := r.there(ctx, db, SQLite); err != nil {
			return err
		} else if there {
			submitOnlineTurn(db, "retired tables "+r.Tables[0], r.turn)
		}
	}
	return nil
}

func (r Retired) turn(ctx context.Context, db *sql.DB) (bool, error) {
	if _, err := runOnlineStep(ctx, db, func(ctx context.Context, tx *sql.Tx) (bool, error) {
		return true, r.takeAway(ctx, tx)
	}); err != nil {
		return false, err
	}
	return true, resumeSwaps(ctx, db)
}

// takeAway takes everything out at once. Online work, also that of an earlier version,
// empties and drops every table that has a name like the one they get (resumeSwaps).
func (r Retired) takeAway(ctx context.Context, tx *sql.Tx) error {
	if err := r.stop(ctx, tx, SQLite); err != nil {
		return err
	}
	// The usual way to rename reads every trigger there is, also those that call the
	// functions of other packages.
	restore, err := legacyAlterTable(ctx, tx)
	if err != nil {
		return err
	}
	for _, table := range r.Tables {
		if err = retireSQLiteTable(ctx, tx, table); err != nil {
			break
		}
	}
	if rerr := restore(); err == nil {
		err = rerr
	}
	return err
}

// RetireSQLiteTables gives tables that nobody uses any more, and their indexes, the names of
// tables on their way out, in the caller's transaction: that takes a moment whatever their
// size. They go behind the pages like every other, or stay if they are large
// (QueueRetiredSQLiteTables), and at once where no server waits.
func RetireSQLiteTables(ctx context.Context, tx *sql.Tx, tables ...string) error {
	restore, err := legacyAlterTable(ctx, tx)
	if err != nil {
		return err
	}
	for _, table := range tables {
		var triggers []string
		if triggers, err = sqliteStrings(ctx, tx, `SELECT name FROM main.sqlite_schema WHERE type='trigger' AND tbl_name=? COLLATE NOCASE`, table); err != nil {
			break
		}
		for _, trigger := range triggers {
			if _, err = tx.ExecContext(ctx, `DROP TRIGGER main.`+quoteIdent(trigger)); err != nil {
				break
			}
		}
		if err == nil {
			err = retireSQLiteTable(ctx, tx, table)
		}
		if err != nil {
			break
		}
	}
	if rerr := restore(); err == nil {
		err = rerr
	}
	return err
}

// QueueRetiredSQLiteTables has the online work look for what RetireSQLiteTables left. Every
// start does so by itself.
func QueueRetiredSQLiteTables(ctx context.Context, db *sql.DB) error { return resumeSwaps(ctx, db) }

// retireSQLiteTable gives table and its indexes names that nobody asks for. What is left of
// the last time may still have the first of them: somebody went back and came again while
// the old rows were being deleted.
func retireSQLiteTable(ctx context.Context, tx *sql.Tx, table string) error {
	if exists, err := sqliteTableExists(ctx, tx, table); err != nil || !exists {
		return err
	}
	number := ""
	for n := 2; ; n++ {
		if taken, err := sqliteTableExists(ctx, tx, newTableSwap(table+number).retired); err != nil {
			return err
		} else if !taken {
			break
		}
		number = fmt.Sprintf("_%d", n)
	}
	retired := newTableSwap(table + number).retired
	if _, err := tx.ExecContext(ctx, `ALTER TABLE `+quoteIdent(table)+` RENAME TO `+quoteIdent(retired)); err != nil {
		return err
	}
	return numberIndexNames(ctx, tx, retired, number)
}

// takeRetiredSQLite is called before the steps of an upgrade. Without a server, which
// would do it afterwards, everything retired goes now.
func takeRetiredSQLite(ctx context.Context, db *sql.DB, served bool) error {
	for _, r := range allRetired() {
		if there, err := r.there(ctx, db, SQLite); err != nil {
			return err
		} else if !there || served && !r.AtOnce {
			continue
		}
		if err := func() error {
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			if _, err := tx.ExecContext(ctx, createMigrationProgress); err != nil {
				return err
			}
			if served {
				err = r.takeAway(ctx, tx)
			} else {
				err = r.take(ctx, tx, SQLite)
			}
			if err != nil {
				return err
			}
			return tx.Commit()
		}(); err != nil {
			return fmt.Errorf("take out %s: %w", r.Tables[0], err)
		}
	}
	return nil
}

const (
	retireLockWait = `3s`
	retireTries    = 3
)

// takeRetiredPostgres takes out everything retired after the steps of an upgrade, in a
// transaction of its own. Dropping is quick there, but it needs the tables for itself: as
// long as an older server of the cluster lives, or others hold a table for longer than a
// few seconds, it stays for the next start.
func takeRetiredPostgres(ctx context.Context, db *sql.DB, log *slog.Logger, gate MigrationGate) error {
	for _, r := range allRetired() {
		if there, err := r.there(ctx, db, Postgres); err != nil {
			return err
		} else if !there {
			continue
		}
		for try := 1; ; try++ {
			err := r.takePostgres(ctx, db, log, gate)
			var refused *pgconn.PgError
			switch {
			case err == nil:
			case ctx.Err() != nil:
				return ctx.Err()
			case errors.As(err, &refused) && refused.Code == "55P03" && try < retireTries:
				continue
			default:
				log.Warn("store: tables of an earlier version stay until the next start", "table", r.Tables[0], "err", err)
			}
			break
		}
	}
	return nil
}

func (r Retired) takePostgres(ctx context.Context, db *sql.DB, log *slog.Logger, gate MigrationGate) error {
	tx, release, err := beginPostgresMigration(ctx, db, log)
	if err != nil {
		return err
	}
	defer func() {
		_ = tx.Rollback()
		release()
		indexBuildReleased(db)
	}()
	if gate != nil {
		// With database.deferMigrations every other live server counts as one that still
		// needs the tables.
		if err := gate(ctx, tx, []string{"retired_tables/1"}); err != nil {
			return err
		}
	}
	if err := ensurePostgresMigrationProgress(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout='`+retireLockWait+`'`); err != nil {
		return err
	}
	if err := r.take(ctx, tx, Postgres); err != nil {
		return err
	}
	return tx.Commit()
}
