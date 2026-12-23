package match

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// A kept NZB is Ready on the providers it was checked on while its file is
// described as it was then. A play may write the record anew at any time, with
// another layout or a password, and nothing has to be repaired after that.
func TestReadyOnAnNZB(t *testing.T) {
	ctx := t.Context()
	s, j := fixture(t)
	db, _ := testDBs.Load(s.Store)
	posting := core.Release{ID: "parent", IndexerID: "idx"}
	key := must(s.Vault.Put(ctx, vault.PutRequest{Release: posting, NZB: []byte(packNZB)}))
	const other = "Signal.S01E03.mkv"
	of := func(name string) vault.Member {
		return vault.Member{Name: name, Size: 1 << 30, Stored: true, Extents: []vault.Extent{{Size: 1 << 30}}}
	}
	layout := func(l vault.Layout) {
		t.Helper()
		l.Container = "raw"
		check(t, s.Vault.SetLayout(ctx, key, l))
	}
	layout(vault.Layout{Members: []vault.Member{of(member)}})
	hold := keep.Hold{ReleaseID: "parent", Protocol: core.ProtocolUsenet, ContentKey: string(key), VaultKey: string(key)}
	route := keep.Route{ProviderID: keep.UsenetProvider, ItemID: "member:1", AccountFP: "set", Origin: keep.OriginServed, Status: keep.RoutePresent, Selection: keep.Selection{Paths: []string{member}}}
	b := keep.Binding{FilePath: member, FileSize: 1 << 30, BoundBy: keep.BoundByMatch}
	ready := func(set string) bool {
		t.Helper()
		p := must(s.Store.Page(ctx, 0, 1, keep.Evidence{Configured: map[string]string{keep.UsenetProvider: set}}))
		return p.Keeps[0].Rows[0].State.Kind == keep.Ready
	}

	// The record that was checked, and not the one stored meanwhile.
	rec, crc, err := vault.ReadRecordFrame(ctx, s.Vault, key)
	check(t, err)
	if !b.Prove(rec, crc, key) {
		t.Fatal("not covered")
	}
	moved := of(member)
	moved.Extents = []vault.Extent{{Offset: 5, Size: 1 << 30}}
	layout(vault.Layout{Members: []vault.Member{moved}})
	if err := s.Store.Publish(ctx, j, hold, route, b); !errors.Is(err, keep.ErrStale) {
		t.Fatal("bound by a record that is no longer there:", err)
	}
	layout(vault.Layout{Members: []vault.Member{of(member)}})
	if !b.Verify(ctx, s.Vault, key) {
		t.Fatal("not covered")
	}
	check(t, s.Store.Publish(ctx, j, hold, route, b))
	if !ready("set") || ready("other") {
		t.Fatal("Ready is not that of the providers it was checked on")
	}

	learned := of(member)
	learned.Season, learned.Episode, learned.PrefixHash = 1, 2, "start"
	password := func() {
		with := strings.Replace(packNZB, "<nzb>", `<nzb><head><meta type="password">x</meta></head>`, 1)
		must(s.Vault.Put(ctx, vault.PutRequest{Release: posting, NZB: []byte(with)}))
	}
	unreadable := func() {
		must(db.(*sql.DB).ExecContext(ctx, `UPDATE vault_releases SET crc=crc+1 WHERE key=?`, key))
		must(s.Vault.Put(ctx, vault.PutRequest{Release: posting, NZB: []byte(packNZB)}))
	}
	for _, tc := range []struct {
		name    string
		rewrite func()
		want    bool
	}{
		{"a play of another episode names that one only", func() { layout(vault.Layout{Members: []vault.Member{of(other)}}) }, true},
		{"what a play learned of the same bytes", func() {
			layout(vault.Layout{Members: []vault.Member{learned}, Volumes: []vault.VolumeLayout{{Size: 9, Verified: true}}})
		}, true},
		{"a password", password, true},
		{"its bytes are somewhere else", func() { layout(vault.Layout{Members: []vault.Member{moved}}) }, false},
		{"described as before again", func() { layout(vault.Layout{Members: []vault.Member{of(member)}}) }, true},
		{"the old record could not be read", unreadable, false},
		{"and is learned again", func() { layout(vault.Layout{Members: []vault.Member{of(member)}}) }, true},
		{"another kind of layout", func() {
			check(t, s.Vault.SetLayout(ctx, key, vault.Layout{Container: "rar", Members: []vault.Member{of(other)}}))
		}, false},
		{"described as before after that", func() { layout(vault.Layout{Members: []vault.Member{of(member)}}) }, true},
		{"a file from before the checksums", func() {
			must(db.(*sql.DB).ExecContext(ctx, `UPDATE vault_members SET file_sum=NULL WHERE key=?`, key))
		}, false},
	} {
		tc.rewrite()
		if got := ready("set"); got != tc.want {
			t.Errorf("%s: Ready %v", tc.name, got)
		}
		rec, _, err := vault.ReadRecordFrame(ctx, s.Vault, key)
		if tc.want && (err != nil || !b.CoveredBy(rec, key)) {
			t.Errorf("%s: Ready with a file the record does not name", tc.name)
		}
	}
}

// PostgreSQL: a title is bound to a file of an NZB while the record is written
// anew, by a layout or by a server that does not have it. Each holds the
// record's row while the other waits for it. A title bound first keeps its file;
// one that comes second is bound to what is stored now or not at all.
func TestBindBesideANewRecord(t *testing.T) {
	const other = "Signal.S01E03.mkv"
	layout := func(names ...string) vault.Layout {
		l := vault.Layout{Container: "raw"}
		for _, name := range names {
			l.Members = append(l.Members, vault.Member{Name: name, Size: 1 << 30, Stored: true, Extents: []vault.Extent{{Size: 1 << 30}}})
		}
		return l
	}
	posting := vault.PutRequest{Release: core.Release{ID: "parent", IndexerID: "idx"}, NZB: []byte(packNZB)}
	for _, tc := range []struct {
		name  string
		write func(ctx context.Context, has, hasNot vault.Store, key vault.Key) error
		stays bool // the new record names the file by itself
	}{
		{"a layout without the file", func(ctx context.Context, has, _ vault.Store, key vault.Key) error {
			return has.SetLayout(ctx, key, layout(other))
		}, false},
		{"a layout with the file", func(ctx context.Context, has, _ vault.Store, key vault.Key) error {
			return has.SetLayout(ctx, key, layout(other, member))
		}, true},
		{"a server without the record", func(ctx context.Context, _, hasNot vault.Store, _ vault.Key) error {
			_, err := hasNot.Put(ctx, posting)
			return err
		}, false},
	} {
		for _, first := range []string{"the title", "the record"} {
			t.Run(tc.name+", first "+first, func(t *testing.T) {
				ctx := t.Context()
				s, j := fixture(t)
				loaded, _ := testDBs.Load(s.Store)
				db := loaded.(*sql.DB)
				if store.DialectOf(db) != store.Postgres {
					t.Skip("SQLite has one writer at a time")
				}
				var asked chan int // with the writer's backend, which has the row then
				var goOn chan struct{}
				open := func(node string) vault.Store {
					return must(vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db, NodeID: node, NeededFiles: func(ctx context.Context, tx *sql.Tx, key vault.Key) ([]string, error) {
						if asked != nil {
							var pid int
							if err := tx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
								return nil, err
							}
							asked <- pid
							<-goOn
						}
						return s.Store.NZBFiles(ctx, tx, key)
					}}))
				}
				has, hasNot := open("a"), open("b")
				key := must(has.Put(ctx, posting))
				check(t, has.SetLayout(ctx, key, layout(member)))
				hold := keep.Hold{ReleaseID: "parent", Protocol: core.ProtocolUsenet, ContentKey: string(key), VaultKey: string(key)}
				route := keep.Route{ProviderID: keep.UsenetProvider, ItemID: "member:1", AccountFP: "set", Origin: keep.OriginServed, Status: keep.RoutePresent, Selection: keep.Selection{Paths: []string{member}}}
				b := keep.Binding{FilePath: member, FileSize: 1 << 30, BoundBy: keep.BoundByMatch}
				if !b.Verify(ctx, has, key) {
					t.Fatal("not covered")
				}
				asked, goOn = make(chan int, 1), make(chan struct{})
				written, published := make(chan error, 1), make(chan error, 1)
				write := func() { written <- tc.write(ctx, has, hasNot, key) }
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
				bound := first == "the title"
				if bound {
					tx := must(db.BeginTx(ctx, nil))
					defer tx.Rollback()
					var pid int
					check(t, tx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid))
					check(t, s.Store.WithTx(tx).Publish(ctx, j, hold, route, b))
					go write()
					waits(pid, written, func() { close(goOn); _ = tx.Rollback() })
					if len(asked) != 0 {
						t.Error("it asked which files are needed before it had the row")
					}
					close(goOn)
					check(t, tx.Commit())
					check(t, <-written)
				} else {
					go write()
					var pid int
					select {
					case pid = <-asked:
					case err := <-written:
						t.Fatal("the record was written without asking:", err)
					}
					go func() { published <- s.Store.Publish(ctx, j, hold, route, b) }()
					waits(pid, published, func() { close(goOn); <-written })
					close(goOn)
					check(t, <-written)
					if err := <-published; !errors.Is(err, keep.ErrStale) {
						t.Fatal("bound by a record that is no longer there:", err)
					}
					if got := must(s.Store.Bindings(ctx, j.KeepID))[0]; got.HoldID != 0 {
						t.Fatalf("%+v", got)
					}
					// The job looks at the record again.
					asked = nil
					if bound = b.Verify(ctx, has, key) || b.Verify(ctx, hasNot, key); bound != tc.stays {
						t.Fatal("covered:", bound)
					}
					if bound {
						check(t, s.Store.Publish(ctx, j, hold, route, b))
					}
				}
				rec, _, err := vault.ReadRecordFrame(ctx, has, key)
				if err != nil {
					rec, _, err = vault.ReadRecordFrame(ctx, hasNot, key)
				}
				check(t, err)
				p := must(s.Store.Page(ctx, 0, 1, keep.Evidence{Configured: map[string]string{keep.UsenetProvider: "set"}}))
				if ready := p.Keeps[0].Rows[0].State.Kind == keep.Ready; ready != bound || b.CoveredBy(rec, key) != bound {
					t.Errorf("bound %v, Ready %v, covered %v", bound, ready, b.CoveredBy(rec, key))
				}
			})
		}
	}
}
