package vault

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// PostgreSQL: a play writes a record's health while its layout is stored, or
// while a server that does not have the record stores it. Whichever is first,
// both take the library's totals before the release's row, and neither fails.
func TestRecordAndHealthLockInOneOrder(t *testing.T) {
	layout := Layout{Container: "raw", Members: []Member{{Name: "one", Size: 10, Stored: true, Extents: []Extent{{File: 0, Size: 10}}}}}
	posting := PutRequest{NZB: []byte(fixture), Release: core.Release{IndexerID: "ix", ID: "r", Name: "The.Matrix.1999.2160p.mkv"}}
	for name, write := range map[string]func(ctx context.Context, has, hasNot Store, k Key) error{
		"a layout": func(ctx context.Context, has, _ Store, k Key) error { return has.SetLayout(ctx, k, layout) },
		"a server without the record": func(ctx context.Context, _, hasNot Store, _ Key) error {
			_, err := hasNot.Put(ctx, posting)
			return err
		},
	} {
		for _, first := range []string{"the record", "the health"} {
			t.Run(name+", first "+first, func(t *testing.T) {
				ctx := t.Context()
				db := store.OpenTest(t)
				if store.DialectOf(db) != store.Postgres {
					t.Skip("SQLite has one writer at a time")
				}
				check := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				var asked chan int // with the writer's backend, which has its locks then
				goOn := make(chan struct{})
				open := func(node string) Store {
					s, err := Open(ctx, Options{Dir: t.TempDir(), DB: db, NodeID: node, NeededFiles: func(ctx context.Context, tx *sql.Tx, _ Key) ([]string, error) {
						if asked != nil {
							var pid int
							if err := tx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
								return nil, err
							}
							asked <- pid
							<-goOn
						}
						return []string{"one"}, nil
					}})
					check(err)
					return s
				}
				has, hasNot := open("a"), open("b")
				k, err := has.Put(ctx, posting)
				check(err)
				check(has.SetLayout(ctx, k, layout))
				// waits returns once pid keeps the second one waiting. free lets
				// both end when it does not, for they must not outlive the database.
				waits := func(pid int, second <-chan error, free func()) {
					t.Helper()
					deadline := time.Now().Add(30 * time.Second)
					for waiting := 0; waiting == 0; time.Sleep(time.Millisecond) {
						select {
						case err := <-second:
							free()
							t.Fatal("the second did not wait:", err)
						default:
						}
						err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_stat_activity WHERE ?=ANY(pg_blocking_pids(pid))`, pid).Scan(&waiting)
						if err != nil || time.Now().After(deadline) {
							free()
							t.Fatal("the second never waited:", err, <-second)
						}
					}
				}
				written, marked := make(chan error, 1), make(chan error, 1)
				if first == "the record" {
					asked = make(chan int, 1)
					go func() { written <- write(ctx, has, hasNot, k) }()
					var pid int
					select {
					case pid = <-asked:
					case err := <-written:
						t.Fatal("the record was written without asking:", err)
					}
					go func() { marked <- has.MarkHealth(ctx, k, HealthOK) }()
					waits(pid, marked, func() { close(goOn); <-written })
					close(goOn)
				} else {
					tx, err := db.BeginTx(ctx, nil)
					check(err)
					defer tx.Rollback()
					var pid int
					check(tx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid))
					// What a health write locks before it comes to its row.
					_, err = tx.ExecContext(ctx, `UPDATE vault_releases SET health=health WHERE FALSE`)
					check(err)
					go func() { written <- write(ctx, has, hasNot, k) }()
					waits(pid, written, func() { _ = tx.Rollback() })
					_, err = tx.ExecContext(ctx, `UPDATE vault_releases SET health=? WHERE key=?`, HealthOK, k)
					if err == nil {
						err = tx.Commit()
					} else {
						_ = tx.Rollback()
					}
					marked <- err
				}
				if err := <-written; err != nil {
					t.Error("the record:", err)
				}
				if err := <-marked; err != nil {
					t.Error("the health:", err)
				}
				if e, err := has.Entry(ctx, k); err != nil || e.Health != HealthOK {
					t.Errorf("%+v, %v", e, err)
				}
			})
		}
	}
}
