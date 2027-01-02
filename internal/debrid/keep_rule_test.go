package debrid

import (
	"context"
	"crypto/sha1"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

var errRuleRecord = errors.New("record unreadable")

// One rule stands before every request that can start a download
// (keepMayLeave): the account takes Keep adds, the server allows downloads,
// and the content is neither private nor dead, in this process or in the
// record that outlives it. It is asked with the values of that moment, so
// it does not matter how late a value changed. An add whose needed file
// selection it would refuse is not sent. An add sent as cached-only needs
// no download permission, and its selection only while an uncached item is
// removed again.
func TestKeepDownloadRule(t *testing.T) {
	keepWaitForClaims(t)
	type place struct {
		name                                      string
		selecting, fallback, resuming, cachedOnly bool
	}
	for _, p := range []place{
		{name: "add"}, {name: "add, cached only", cachedOnly: true},
		{name: "selection", selecting: true}, {name: "selection, cached only", selecting: true, cachedOnly: true},
		{name: "fallback", selecting: true, fallback: true}, {name: "fallback, cached only", selecting: true, fallback: true, cachedOnly: true},
		{name: "resume", selecting: true, resuming: true}, {name: "resume, fallback", selecting: true, fallback: true, resuming: true},
	} {
		for _, cond := range []struct {
			name string
			err  error
			stop string
		}{
			{name: "nothing"},
			{"seen private", errKeepPrivate, "a private item on the account waits for a file selection"},
			{"recorded as private", errKeepPrivate, "a private item on the account waits for a file selection"}, // as after a restart
			{"stored as private", errKeepPrivate, "a private item on the account waits for a file selection"},   // by a Play, before a restart
			{"downloads off", errKeepDownloadOff, "download permission unavailable"},
			{"removal off", errKeepTrialStays, KeepStopTrial},
			{"dead", errKeepDead, ""},
			{"adds off", ErrKeepAddsOff, "adds disabled"},
			{"record unreadable", errRuleRecord, ""},
		} {
			for _, when := range []string{"before", "during the authorization", "after it"} {
				if when == "after it" && p.selecting {
					continue // nothing runs between a selection's authorization and its last check
				}
				t.Run(p.name+"/"+cond.name+"/"+when, func(t *testing.T) {
					t.Cleanup(core.ForgetPrivateHashes)
					db := store.OpenTest(t)
					a := newRDSelect(t, p.resuming, p.fallback, "/Show.S01E01.mkv", "/Show.S01E02.mkv")
					s := keepAll(a.f.service(db, nil))
					setRemoval(s, true)
					id := s.active()[0].config().ID
					rel := keepEpisode()
					rel.ID = strings.Repeat("0a", 20)
					allowed, record, broken := !p.cachedOnly, KeepContent{}, false
					change := func() {
						switch cond.name {
						case "seen private":
							core.NotePrivateHashes(context.Background(), []string{testHash})
						case "recorded as private":
							record.Private = true
						case "stored as private":
							storePrivate(t, db, rel)
						case "downloads off":
							allowed = false
						case "removal off":
							setRemoval(s, false)
						case "dead":
							record.Dead = true
						case "adds off":
							s.keepAdds.set(false, "realdebrid")
						case "record unreadable":
							broken = true
						}
					}
					content := func(context.Context) (KeepContent, error) {
						if broken {
							return KeepContent{}, errRuleRecord
						}
						known := record
						private, err := s.StoredPrivate(context.Background(), testHash, rel.ID)
						known.Private = known.Private || private
						return known, err
					}
					// The selection request under test: the first, or the one
					// after the refused pack.
					first := 0
					if p.fallback {
						first = 1
					}
					authorizeSelect := func(context.Context, KeepSelection) error {
						if p.selecting && when == "during the authorization" && len(a.selects()) == first {
							change()
						}
						return nil
					}
					if p.fallback && when == "before" {
						a.onSelect = change // the pack was refused
					}
					allow := func() bool { return allowed }
					var got KeepDispatch
					var receipt KeepReceipt
					var err error
					switch {
					case p.resuming:
						fp := s.active()[0].accountFP()
						insertClaim(t, db, removingClaim{id: "claim", provider: id, kind: "realdebrid", account: fp, hash: testHash, install: claimTestInstall, itemKind: itemTorrent, item: "77"})
						if _, err := db.ExecContext(t.Context(), `UPDATE debrid_claims SET lane='keep-add',proof='strong',origin='created' WHERE claim_id='claim'`); err != nil {
							t.Fatal(err)
						}
						if when == "before" && !p.fallback {
							change()
						}
						err = s.ResumeKeepSelection(t.Context(), id, KeepResume{ClaimID: "claim", CredentialFP: fp, ItemID: "77", Release: rel,
							AllowDownload: allow, Content: content, AuthorizeSelect: authorizeSelect})
					default:
						switch {
						case when == "before" && !p.selecting:
							change()
						case when == "before" && !p.fallback:
							a.onAdd = change // the item is made, nothing selected yet
						case when == "after it":
							s.keepBeforeSend = change
						}
						receipt, err = s.AcquireForKeep(t.Context(), id, KeepAdd{Purpose: KeepPurposeNew, Release: rel, Download: !p.cachedOnly,
							AllowDownload: allow, Content: content, AuthorizeSelect: authorizeSelect,
							Authorize: func(_ context.Context, d KeepDispatch) error {
								got = d
								if when == "during the authorization" && !p.selecting {
									change()
								}
								return nil
							}})
					}
					want, wantStop := cond.err, cond.stop
					switch {
					case p.cachedOnly && cond.name == "downloads off", !p.cachedOnly && cond.name == "removal off":
						want = nil
					case !p.selecting && when == "before" && errors.Is(want, errKeepPrivate):
						want = core.ErrPrivateUncached // built as private: this account can never serve it
					}
					// Between two requests the account's own gate sees the switch
					// first; a failed read is a refusal without a name.
					if p.selecting && (cond.name == "adds off" && errors.Is(err, errBackgroundUndecided) || p.resuming && cond.name == "record unreadable" && errors.Is(err, ErrKeepDenied)) {
						want = err
						if p.resuming {
							wantStop = ""
						}
					}
					if want == nil {
						if n := first + 1; err != nil || len(a.selects()) != n || !p.resuming && (a.f.adds.Load() != 1 || got.CachedOnly != p.cachedOnly) {
							t.Fatalf("selections %v, %d adds, %v; want %d", a.selects(), a.f.adds.Load(), err, n)
						}
						return
					}
					if !errors.Is(err, want) || len(a.selects()) != map[bool]int{true: first}[p.selecting] {
						t.Fatalf("selections %v, %v; want %v", a.selects(), err, want)
					}
					if !p.selecting {
						class := KeepPreSendOf(err)
						if receipt.Sent || a.f.adds.Load() != 0 || class == KeepPreSendRefused != (errors.Is(want, core.ErrPrivateUncached) || errors.Is(want, errKeepDead)) || KeepTrialStays(err) != (cond.name == "removal off") {
							t.Fatalf("receipt %+v, %d adds, class %v, %v; want nothing sent", receipt, a.f.adds.Load(), class, err)
						}
						return
					}
					if p.resuming {
						if KeepContentRefused(err) != errors.Is(want, errKeepDead) || KeepSelectionStop(err, false) != wantStop {
							t.Fatalf("stop %q, %v", KeepSelectionStop(err, false), err)
						}
						return
					}
					// An item seen private after a cached-only add is removed.
					// Dead content ends the add too; anything else waits.
					removed := p.cachedOnly && errors.Is(want, errKeepPrivate)
					stop, outcome := wantStop, KeepInterrupted
					if removed || errors.Is(want, errKeepDead) {
						stop, outcome = "", KeepFailed
					}
					if receipt.Outcome != outcome || receipt.SelectionStop != stop || (a.f.removes.Load() != 0) != removed {
						t.Fatalf("receipt %+v, %d removals, %v; want %s, stop %q", receipt, a.f.removes.Load(), err, outcome, stop)
					}
				})
			}
		}
	}
}

// Private content is not sent to an account that serves a torrent only
// once its files are selected; elsewhere it leaves as a bare hash, cached
// only, and the caller records it as private.
func TestKeepPrivateAddPerProvider(t *testing.T) {
	for _, kind := range lifecycleKinds {
		if kind == "premiumize" || kind == "debridge" {
			continue // cached content is served there without an add
		}
		t.Run(kind, func(t *testing.T) {
			f := newLifecycle(t, kind, "ready")
			f.cached.Store(true)
			s := keepAll(f.service(store.OpenTest(t), nil))
			var got KeepDispatch
			// The hint gets it past the check of what is cached.
			r, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true, Hinted: true,
				Content:         func(context.Context) (KeepContent, error) { return KeepContent{Private: true}, nil },
				AuthorizeSelect: func(context.Context, KeepSelection) error { return nil },
				Authorize:       func(_ context.Context, d KeepDispatch) error { got = d; return nil }})
			if kind == "realdebrid" || kind == "alldebrid" { // it cannot tell what is cached either
				if r.Sent || f.adds.Load() != 0 || KeepPreSendOf(err) != KeepPreSendRefused {
					t.Fatalf("receipt %+v, %d adds, %v", r, f.adds.Load(), err)
				}
				return
			}
			if !r.Sent || f.adds.Load() != 1 || !got.Private || !got.CachedOnly {
				t.Fatalf("receipt %+v, %d adds, dispatch %+v, %v", r, f.adds.Load(), got, err)
			}
		})
	}
}

// The same rule says which waiting selections reconciliation makes ready.
func TestKeepResumeStop(t *testing.T) {
	s := keepAll(newLifecycle(t, "realdebrid", "ready").service(store.OpenTest(t), nil))
	c := KeepClaim{InstallID: claimTestInstall, Lane: "keep-add", State: claimAcked, Origin: originCreated, Proof: proofStrong, ItemKind: itemTorrent, ItemID: "77"}
	can := func(k KeepContent, downloads bool) string {
		return s.KeepResumeStop(c, "77", testHash, k, downloads)
	}
	got := []string{can(KeepContent{}, true), can(KeepContent{Private: true}, true), can(KeepContent{Dead: true}, true), can(KeepContent{}, false)}
	t.Cleanup(core.ForgetPrivateHashes)
	core.NotePrivateHashes(t.Context(), []string{testHash})
	got = append(got, can(KeepContent{}, true))
	core.ForgetPrivateHashes()
	s.keepAdds.set(false, "realdebrid")
	got = append(got, can(KeepContent{}, true))
	s.keepAdds.set(true, "realdebrid")
	c.Lane = "kept-put-back"
	got = append(got, can(KeepContent{}, true))
	c.InstallID = "another"
	got = append(got, can(KeepContent{}, true))
	c.InstallID, c.Proof = claimTestInstall, proofWeak
	got = append(got, can(KeepContent{}, true))
	const private = "a private item on the account waits for a file selection"
	if want := []string{"", private, "selection unavailable on this installation", "download permission unavailable", private, "adds disabled", "", "another installation", "creation or item identity not confirmed"}; !slices.Equal(got, want) {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

// storePrivate stores the descriptor a Play of rel left, for content that
// was private, and forgets what this process saw of it, as a restart does.
func storePrivate(t *testing.T, db *sql.DB, rel core.Release) {
	t.Helper()
	target := core.ReleaseTarget{}
	if rel.Target != nil {
		target = *rel.Target
	}
	target.WantedLanguages = []string{"xx"} // its viewer's, which Keep does not have
	rel.Target = &target
	p := Payload{Key: payloadKey(rel), ReleaseID: rel.ID, InfoHash: strings.ToUpper(testHash), Size: 1, Private: true}
	if _, err := db.ExecContext(context.Background(), `INSERT INTO debrid_payloads(release_key,payload,updated_at) VALUES(?,?,1)`, p.Key, string(p.Encode())); err != nil {
		t.Fatal(err)
	}
	core.ForgetPrivateHashes()
}

// The descriptors stored for playing one release say whether its torrent is
// private, whatever file, viewer or age they are of. Other releases' rows
// are not read, and a failed read is not an answer.
func TestStoredPrivate(t *testing.T) {
	const id = "00000000000000000000000000000000000000a9"
	other := strings.Repeat("e", 40)
	for _, tc := range []struct {
		name, key, hash string
		private         bool
		want            bool
	}{
		{"the release", id, testHash, true, true},
		{"one file of it", id + "|s1e2|lang:[\"en\"]:", testHash, true, true},
		{"its hash in capitals", id + "|movie:x", strings.ToUpper(testHash), true, true},
		{"public", id, testHash, false, false},
		{"another kind of id", "plugin:\xc3\xbf", testHash, true, true},
		{"one file of it, another kind of id", "plugin:\xc3\xbf|s1e2", testHash, true, true},
		{"longer, another kind of id", "plugin:\xc3\xbf2|s1e2", testHash, true, false},
		{"other content", id, other, true, false},
		{"the release before", "00000000000000000000000000000000000000a8|s1e2", testHash, true, false},
		{"the release after", "00000000000000000000000000000000000000aa", testHash, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core.ForgetPrivateHashes()
			t.Cleanup(core.ForgetPrivateHashes)
			db := store.OpenTest(t)
			s := newLifecycle(t, "realdebrid", "ready").service(db, nil)
			raw := Payload{Key: tc.key, InfoHash: tc.hash, Size: 1, Private: tc.private}.Encode()
			if _, err := db.ExecContext(t.Context(), `INSERT INTO debrid_payloads(release_key,payload,updated_at) VALUES(?,?,1)`, tc.key, string(raw)); err != nil {
				t.Fatal(err)
			}
			id := id
			if strings.HasPrefix(tc.key, "plugin:") {
				id = "plugin:\xc3\xbf"
			}
			got, err := s.StoredPrivate(t.Context(), testHash, id)
			if err != nil || got != tc.want || core.PrivateHashSeen(testHash) != tc.want {
				t.Fatalf("private = %v, %v (known here: %v), want %v", got, err, core.PrivateHashSeen(testHash), tc.want)
			}
			if got, err := s.StoredPrivate(t.Context(), testHash, ""); got || err != nil {
				t.Fatalf("without a release: %v, %v", got, err)
			}
			if _, err := db.ExecContext(t.Context(), `DROP TABLE debrid_payloads`); err != nil {
				t.Fatal(err)
			}
			if got, err := s.StoredPrivate(t.Context(), testHash, id); got || err == nil {
				t.Fatalf("unreadable: %v, %v", got, err)
			}
		})
	}
}

// The whole table is read a page at a time: every private descriptor is
// noted, whatever its release, age and page. A row that cannot be decoded
// is passed over, and a failed read is an error.
func TestNoteStoredPrivate(t *testing.T) {
	for _, n := range []int{0, 1, storedPage - 1, storedPage, storedPage + 1, 2*storedPage + 7} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			t.Cleanup(core.ForgetPrivateHashes)
			db := store.OpenTest(t)
			s := newLifecycle(t, "realdebrid", "ready").service(db, nil)
			hash := func(i int) string { return fmt.Sprintf("%040x", i+1) }
			storeDescriptors(t, db, n, func(i int) string {
				if i%5 == 3 {
					return `broken "private":true`
				}
				return string(Payload{InfoHash: strings.ToUpper(hash(i)), Size: 1, Private: i%5 != 1}.Encode())
			})
			core.ForgetPrivateHashes()
			if err := s.NoteStoredPrivate(t.Context()); err != nil {
				t.Fatal(err)
			}
			for i := range n {
				if got, want := core.PrivateHashSeen(hash(i)), i%5 != 1 && i%5 != 3; got != want {
					t.Fatalf("row %d of %d: private %v, want %v", i, n, got, want)
				}
			}
			if _, err := db.ExecContext(t.Context(), `DROP TABLE debrid_payloads`); err != nil {
				t.Fatal(err)
			}
			if s.NoteStoredPrivate(t.Context()) == nil {
				t.Fatal("a failed read passed")
			}
		})
	}
}

// storeDescriptors stores n descriptors with the bodies body gives.
func storeDescriptors(t testing.TB, db *sql.DB, n int, body func(int) string) {
	t.Helper()
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := range n {
		if _, err := tx.Exec(`INSERT INTO debrid_payloads(release_key,payload,updated_at) VALUES(?,?,1)`, fmt.Sprintf("%040x|s1e%d", sha1.Sum([]byte{byte(i), byte(i >> 8), byte(i >> 16)}), i%24), body(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// How long the read before a term's first add takes on a large table: 50,000
// descriptors of a usual size, one in twenty private.
func BenchmarkNoteStoredPrivate(b *testing.B) {
	db := store.OpenTest(b)
	s := &Service{db: db}
	storeDescriptors(b, db, 50_000, func(i int) string {
		return string(Payload{InfoHash: fmt.Sprintf("%040x", i+1), Size: 1 << 32, Private: i%20 == 0, Path: strings.Repeat("Folder/", 8) + "file.mkv",
			URL: "https://cdn.example/" + strings.Repeat("x", 600), Magnet: "magnet:?xt=urn:btih:" + strings.Repeat("y", 400), Release: strings.Repeat("name.", 16)}.Encode())
	})
	for b.Loop() {
		if err := s.NoteStoredPrivate(b.Context()); err != nil {
			b.Fatal(err)
		}
	}
}
