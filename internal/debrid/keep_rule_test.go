package debrid

import (
	"context"
	"errors"
	"slices"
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
					allowed, record, broken := !p.cachedOnly, KeepContent{}, false
					change := func() {
						switch cond.name {
						case "seen private":
							core.NotePrivateHashes(context.Background(), []string{testHash})
						case "recorded as private":
							record.Private = true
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
						return record, nil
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
						err = s.ResumeKeepSelection(t.Context(), id, KeepResume{ClaimID: "claim", CredentialFP: fp, ItemID: "77", Release: keepEpisode(),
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
						receipt, err = s.AcquireForKeep(t.Context(), id, KeepAdd{Purpose: KeepPurposeNew, Release: keepEpisode(), Download: !p.cachedOnly,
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
func TestCanResumeKeepSelectionRule(t *testing.T) {
	s := keepAll(newLifecycle(t, "realdebrid", "ready").service(store.OpenTest(t), nil))
	c := KeepClaim{InstallID: claimTestInstall, Lane: "keep-add", State: claimAcked, Origin: originCreated, Proof: proofStrong, ItemKind: itemTorrent, ItemID: "77"}
	can := func(k KeepContent, downloads bool) bool {
		return s.CanResumeKeepSelection(c, "77", testHash, k, downloads)
	}
	got := []bool{can(KeepContent{}, true), can(KeepContent{Private: true}, true), can(KeepContent{Dead: true}, true), can(KeepContent{}, false)}
	t.Cleanup(core.ForgetPrivateHashes)
	core.NotePrivateHashes(t.Context(), []string{testHash})
	got = append(got, can(KeepContent{}, true))
	core.ForgetPrivateHashes()
	s.keepAdds.set(false, "realdebrid")
	if got = append(got, can(KeepContent{}, true)); !slices.Equal(got, []bool{true, false, false, false, false, false}) {
		t.Fatal(got)
	}
}
