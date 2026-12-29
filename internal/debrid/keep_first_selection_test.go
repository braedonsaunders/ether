package debrid

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// A selection sent again asks what the first one asks of the chosen file: a
// block Play or Keep met before stands until its own end and costs no
// selection, and a new one is remembered by Keep, never by Play.
func TestResumeAsksRememberedBlock(t *testing.T) {
	for _, remembered := range []bool{true, false} {
		t.Run(fmt.Sprintf("remembered %v", remembered), func(t *testing.T) {
			db := store.OpenTest(t)
			a := newRDSelect(t, true, false, "/Show.S01E01.mkv", "/Show.S01E02.mkv")
			a.deny = true
			s := keepAll(a.f.service(db, nil))
			e := s.active()[0]
			fp := e.accountFP()
			insertClaim(t, db, removingClaim{id: "claim", provider: "account", kind: "realdebrid", account: fp, hash: testHash, install: claimTestInstall, itemKind: itemTorrent, item: "77"})
			if _, err := db.ExecContext(t.Context(), `UPDATE debrid_claims SET lane='keep-add',proof='strong',origin='created' WHERE claim_id='claim'`); err != nil {
				t.Fatal(err)
			}
			chosen := a.files[1]
			key := fileAnswerKey(testHash, chosen.Path, chosen.Bytes, strconv.Itoa(chosen.ID))
			ends := a.f.clock.now().Add(answerBlockedTTL)
			if remembered {
				e.api.writeAnswer(t.Context(), key, learnedAnswer{verdict: answerBlockedFile}, a.f.clock.now())
				a.f.clock.add(2 * 24 * time.Hour)
			}
			allowed := 0
			err := s.ResumeKeepSelection(t.Context(), "account", KeepResume{ClaimID: "claim", CredentialFP: fp, ItemID: "77", Release: keepEpisode(),
				AllowDownload: func() bool { return true }, AuthorizeSelect: func(context.Context, KeepSelection) error { allowed++; return nil }})
			var want []string
			if !remembered {
				want = []string{"77:2,1", "77:2"}
			}
			if !errors.Is(err, ErrBlockedFile) || KeepSelectionStop(err, true) != "file blocked by the provider" || !slices.Equal(a.selects(), want) || allowed != len(want) {
				t.Fatalf("%v, selections %v, %d allowed", err, a.selects(), allowed)
			}
			if until := KeepStopUntil(err, a.f.clock.now()); until.Sub(ends).Abs() > time.Second {
				t.Fatalf("stopped until %v, want %v", until, ends)
			}
			st, rerr := s.readKeepState(t.Context(), e)
			if _, marked := st.marked(testHash); rerr != nil || marked == remembered {
				t.Fatalf("Keep's memory %+v, %v", st, rerr)
			}
			if got := e.api.answer(t.Context(), key, a.f.clock.now()).verdict == answerBlockedFile; got != remembered {
				t.Fatalf("Play finds the file blocked: %v", got)
			}
		})
	}
}

// The first selection of a Keep add is sent only for the item and content
// the add named, as a later one is. An answer that does not name the item is
// no answer: the add stays open and is asked about again. Play's selection
// asks as before.
func TestFirstSelectionAsksIdentity(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*rdInfo)
		stop string
		ok   bool
	}{
		{"as added", nil, "", true},
		{"other content", func(i *rdInfo) { i.Hash = strings.Repeat("b", 40) }, "", false}, // the item is gone
		{"no content named", func(i *rdInfo) { i.Hash = "" }, "", false},
		{"another item", func(i *rdInfo) { i.ID = "78" }, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newRDSelect(t, false, false, "/Film.mkv")
			a.edit = tc.edit
			s := keepAll(a.f.service(store.OpenTest(t), nil))
			r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
			if (err == nil) != tc.ok || (len(a.selects()) == 1) != tc.ok || r.ItemID != "77" || r.SelectionStop != tc.stop || a.f.removes.Load() != 0 {
				t.Fatalf("selections %v, receipt %+v, %v", a.selects(), r, err)
			}
		})
	}
}
