package store

import (
	"context"
	"database/sql"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// A long read of Ether's own that didn't say so is named in the log with its statement, and
// nobody is told to look for another program. Once it has ended, it isn't named any more.
func TestWALHoldNamesEthersOwnReader(t *testing.T) {
	type read = func(t *testing.T, db *sql.DB) (end func())
	begin := func(query string, transaction bool) read {
		return func(t *testing.T, db *sql.DB) func() {
			t.Helper()
			if transaction {
				tx, err := db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
				if err != nil {
					t.Fatal(err)
				}
				var n int
				if err := tx.QueryRow(query).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return func() { _ = tx.Rollback() }
			}
			rows, err := db.Query(query)
			if err != nil {
				t.Fatal(err)
			}
			if !rows.Next() {
				t.Fatal("no row")
			}
			return func() { rows.Close() }
		}
	}
	for name, one := range map[string]read{
		"rows":        begin("SELECT id\n\tFROM hold_rows", false),
		"transaction": begin("SELECT id\n\tFROM hold_rows", true),
	} {
		t.Run(name, func(t *testing.T) {
			var lines []string
			prev := slog.Default()
			slog.SetDefault(slog.New(lineLog{add: func(line string) { lines = append(lines, line) }}))
			t.Cleanup(func() { slog.SetDefault(prev) })
			db, gate, path := openHoldDB(t)
			reports := make(chan WALHoldReport, 4)
			defer SetWALHoldReporter(t.Context(), db, func(r WALHoldReport) { reports <- r })()
			end := one(t, db)
			defer end()
			since := func(at time.Time) {
				gate.conns.Range(func(c, _ any) bool {
					if read := c.(*sqliteConn).reading.Load(); read != nil {
						read.since = at
					}
					return true
				})
			}
			since(time.Now().Add(-2 * walHoldReportAfter))
			told := func() string {
				t.Helper()
				gate.mu.Lock()
				hold := &walHold{done: make(chan struct{}), began: time.Now().Add(-walHoldReportAfter), settled: -1}
				before := gate.walHold
				gate.walHold = hold
				gate.mu.Unlock()
				defer func() { gate.mu.Lock(); gate.walHold = before; gate.mu.Unlock() }()
				lines = nil
				gate.reportStuckHold(hold, 0, 1, nil)
				return strings.Join(lines, "\n")
			}
			if line := told(); !strings.Contains(line, "one of Ether's own reads") || !strings.Contains(line, "SELECT id FROM hold_rows") || len(reports) != 0 {
				t.Errorf("%d reports, the log says: %s", len(reports), line)
			}
			// It began when the log was already held: somebody else holds it, too.
			since(time.Now().Add(-walHoldReportAfter / 2))
			if line := told(); !strings.Contains(line, "an unannounced reader") || !strings.Contains(line, "SELECT id FROM hold_rows") || len(reports) != 1 {
				t.Errorf("begun later: %d reports, the log says: %s", len(reports), line)
			}
			end()
			outside := pinOutside(t, path)
			defer outside()
			if line := told(); !strings.Contains(line, "an unannounced reader") || strings.Contains(line, "hold_rows") || len(reports) != 2 {
				t.Errorf("after it: %d reports, the log says: %s", len(reports), line)
			}
		})
	}
}

type lineLog struct{ add func(string) }

func (l lineLog) Enabled(context.Context, slog.Level) bool { return true }
func (l lineLog) WithAttrs([]slog.Attr) slog.Handler       { return l }
func (l lineLog) WithGroup(string) slog.Handler            { return l }
func (l lineLog) Handle(_ context.Context, r slog.Record) error {
	if !strings.HasPrefix(r.Message, "store: a reader has kept") && !strings.HasPrefix(r.Message, "store: somebody waits long") {
		return nil
	}
	line := r.Message
	r.Attrs(func(a slog.Attr) bool { line += " " + a.String(); return true })
	l.add(line)
	return nil
}
