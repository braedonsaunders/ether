package resolver

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/stream"
)

// Every place that notes a failed copy, and everything that makes Ether forget it: a
// passed check, and other accounts while the server runs or while it is off. The
// release's facts are learned between the note and the check, which gives the upload
// another name. What an owner blocked and what is a wrong file stays, and so does
// another copy's failure as long as the accounts are the same.
func TestEveryNoteOfAFailedCopyIsForgotten(t *testing.T) {
	missing := fmt.Errorf("%w: rar set lacks volumes: %w", stream.ErrIncomplete, core.ErrReleaseRejected)
	notes := map[string]func(*Service, core.Release, []string){
		"a failed check": func(s *Service, r core.Release, keys []string) {
			s.recordFailedValidation(t.Context(), r, validation{err: missing, healthChecked: true, extraContentKeys: keys})
		},
		"a failed discovery": func(s *Service, r core.Release, _ []string) { s.noteFailedHealth(r.ID) },
		"a failed fetch": func(s *Service, r core.Release, keys []string) {
			s.noteFailedGrab(t.Context(), append(slices.Clone(keys), r.ID, r.UploadContentID()), "gone")
		},
		"it broke while it played": func(s *Service, r core.Release, _ []string) {
			_ = s.MarkBad(t.Context(), r.ID, "encoder input failed")
		},
		"a sampled check": func(s *Service, r core.Release, _ []string) {
			s.recordUsenetVerdict(r, []byte(scopedNZB), false, "missing")
		},
	}
	passed := func(run *scopeRun, _ func(...string)) {
		if err := run.s.KeptCopyPassed(t.Context(), run.key); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name          string
		then          func(run *scopeRun, start func(...string))
		copy, another bool // forgotten
	}{
		{"nothing", func(*scopeRun, func(...string)) {}, false, false},
		{"a restart with the same accounts", func(_ *scopeRun, start func(...string)) { start("main") }, false, false},
		{"a passed check", passed, true, false},
		{"a passed check after a restart", func(run *scopeRun, start func(...string)) { start("main"); passed(run, start) }, true, false},
		{"another account", func(run *scopeRun, _ func(...string)) { run.s.UpdateConfig(accounts("main", "second")) }, true, true},
		{"another account while the server is off", func(_ *scopeRun, start func(...string)) { start("main", "second") }, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := newScopeRun(t, "sqlite")
			var whole []string
			start := func(ids ...string) {
				if run.s != nil {
					_ = run.s.Close()
				}
				whole = []string{}
				run.s = New(&fakeIndexer{}, run.v, run.db, accounts(ids...), Options{Vault: run.lib, Verifier: run.v,
					ProviderScope:         func() (string, bool) { return run.scope, run.locked },
					CopyFailuresForgotten: func(ids []string) { whole = ids }})
				t.Cleanup(func() { _ = run.s.Close() })
			}
			start("main")
			title := core.MovieKey(9020)
			found := func(id, name string) core.Release {
				r := rel(id, name, 7000)
				r.IndexerID, r.Protocol, r.Poster, r.UsenetDate = "idx1", core.ProtocolUsenet, "poster@example.com", time.Now().Add(-48*time.Hour)
				r.Info = releaseparse.Parse(name)
				r.Info.Height = 0
				return r
			}
			first := found("idx1-rel", "Movie.2020.WEB-DL.x264-OTHER")
			learned := first
			learned.Info.Height = 1080
			another, wrong, blocked := found("idx1-another", "Movie.2020.WEB-DL.x264-ELSE"), found("idx1-wrong", "Movie.2020.WEB-DL.x264-WRONG"), found("idx1-blocked", "Movie.2020.WEB-DL.x264-NO")
			another.Size += 1 << 30
			if first.UploadContentID() == learned.UploadContentID() {
				t.Fatal("the facts do not change the upload's name")
			}
			_, keys := run.s.learnReleaseContent(t.Context(), title, first, []byte(scopedNZB))
			for name, note := range notes {
				note(run.s, first, keys)
				if name != "a sampled check" && !run.s.VersionSourceUnavailable(title, first) {
					t.Fatalf("%s is not known", name)
				}
			}
			_ = run.s.MarkBad(t.Context(), another.ID, "encoder input failed")
			_ = run.s.MarkBad(t.Context(), wrong.ID, core.ReasonOtherTitle)
			if _, err := run.s.Block(t.Context(), BlockRequest{ReleaseID: blocked.ID, TitleKey: title}, "no"); err != nil {
				t.Fatal(err)
			}
			run.s.learnReleaseContent(t.Context(), title, learned, []byte(scopedNZB))
			if err := run.s.flushBookkeeping(t.Context()); err != nil {
				t.Fatal(err)
			}

			tc.then(run, start)
			check := func(when string) {
				t.Helper()
				for name, r := range map[string]core.Release{"as found": first, "as learned": learned} {
					if known := run.s.VersionSourceUnavailable(title, r); known == tc.copy {
						t.Errorf("%s, %s: known as broken %t", when, name, known)
					}
				}
				if known := run.s.VersionSourceUnavailable(title, another); known == tc.another {
					t.Errorf("%s: the other copy is known as broken %t", when, known)
				}
				if !run.s.VersionSourceUnavailable(title, wrong) || !run.s.VersionSourceUnavailable(title, blocked) {
					t.Errorf("%s: a wrong file or an owner's block is forgotten", when)
				}
			}
			check("then")
			if _, bad := run.s.usenetVerdicts.Lookup(time.Now(), "", "", string(run.key)); tc.copy && bad {
				t.Error("the sampled check still counts")
			}
			if tc.another && whole != nil || tc.copy && !tc.another && !slices.Contains(whole, first.ID) || !tc.copy && len(whole) != 0 {
				t.Errorf("playback was told of %q", whole)
			}
			start(map[bool][]string{false: {"main"}, true: {"main", "second"}}[tc.another]...)
			check("after a restart")
		})
	}
}

func accounts(ids ...string) config.Config {
	cfg := testCfg()
	for _, id := range ids {
		cfg.Usenet.Providers = append(cfg.Usenet.Providers, config.UsenetProvider{ID: id, Host: id + ".example", Enabled: true})
	}
	return cfg
}
