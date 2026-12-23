package match

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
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
