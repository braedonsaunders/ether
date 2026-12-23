package resolver

import (
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/vault"
)

const keptPost = `<nzb><file subject="&quot;The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-TOP.mkv&quot; yEnc (1/1)" poster="A" date="1700000000"><groups><group>g</group></groups><segments><segment bytes="500" number="1">one@x</segment></segments></file>%</nzb>`

// keptPosting has w keep its title from an NZB instead of a torrent. extra is a second
// film in the posting.
func (w *keptWorld) keptPosting(extra bool) keep.Held {
	w.t.Helper()
	more, layout := "", vault.Layout{Container: "raw", Members: []vault.Member{{Name: keptFilmPath, Size: keptFilmSize, Stored: true, Extents: []vault.Extent{{Size: keptFilmSize}}}}}
	if extra {
		more = `<file subject="&quot;The.Signal.1999.Extended.1080p.mkv&quot; yEnc (1/1)" poster="A" date="1700000000"><groups><group>g</group></groups><segments><segment bytes="900" number="1">two@x</segment></segments></file>`
		layout.Members = append(layout.Members, vault.Member{Name: "The.Signal.1999.Extended.1080p.mkv", Size: 2 * keptFilmSize, Stored: true, Extents: []vault.Extent{{File: 1, Size: 2 * keptFilmSize}}})
	}
	r := core.Release{ID: "post", GUID: "post", IndexerID: "ix", Indexer: "fake", Name: keptFilmName, Size: keptFilmSize, PubDate: time.Now().Add(-30 * 24 * time.Hour), Grabs: 10}
	key, err := w.lib.Put(w.ctx, vault.PutRequest{NZB: []byte(strings.Replace(keptPost, "%", more, 1)), Release: r, Year: 1999})
	if err != nil {
		w.t.Fatal(err)
	}
	if err := w.lib.SetLayout(w.ctx, key, layout); err != nil {
		w.t.Fatal(err)
	}
	rec, _, err := vault.ReadRecordFrame(w.ctx, w.lib, key)
	if err != nil {
		w.t.Fatal(err)
	}
	_, sum, ok := vault.FileSum(rec, keptFilmPath)
	if !ok {
		w.t.Fatal("not described")
	}
	held := w.held
	held.Protocol, held.VaultKey, held.InfoHash, held.PayloadCRC = keep.UsenetProtocol, string(key), string(key), sum
	held.Routes = []keep.HeldRoute{{ProviderID: keep.UsenetProvider, AccountFP: "old", CredentialFP: "set", ItemID: "member", Status: keep.RoutePresent}}
	return held
}

// A kept NZB plays from what is stored, without a search or a download, and is the
// file Keep is bound to. When an article is missing Keep is told of the file, and the
// play goes its ordinary way.
func TestKeptNZBPlays(t *testing.T) {
	for _, tc := range []struct {
		name   string
		pack   bool
		dead   bool
		gone   bool
		change func(w *keptWorld, h *keep.Held)
		fell   string
	}{
		{name: "alone in its posting"},
		{name: "beside a bigger one", pack: true},
		{name: "in a posting marked as dead", dead: true},
		{name: "an article is missing", gone: true, fell: "open"},
		{name: "the file is another now", fell: "proof", change: func(w *keptWorld, h *keep.Held) { h.PayloadCRC++ }},
		{name: "without Usenet providers", fell: "account", change: func(w *keptWorld, h *keep.Held) { h.Routes[0].CredentialFP = "none" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newKeptWorld(t, filmSetup())
			held := w.keptPosting(tc.pack)
			if tc.dead {
				if err := w.lib.MarkHealth(w.ctx, vault.Key(held.VaultKey), vault.HealthDead); err != nil {
					t.Fatal(err)
				}
			}
			if tc.change != nil {
				tc.change(w, &held)
			}
			var inner core.Indexer = failingIndexer{t}
			if tc.fell != "" {
				inner = &fakeIndexer{releases: []core.Release{keptOther()}}
			}
			var told []string
			s := w.resolver(&held, inner, func(o *Options) {
				o.KeptMissing = func(h keep.Held) { told = append(told, h.FilePath) }
			})
			s.keptCredentials = func() map[string]string { return map[string]string{keep.UsenetProvider: "set"} }
			if s.health = (fakeHealth{}); tc.gone {
				s.health = fakeHealth{unhealthy: map[string]bool{"one@x": true}}
			}
			res, err := w.play(s, w.ctx, webCaps(), nil)
			status := s.KeptPlayStatus()
			if tc.fell != "" {
				if status["served"] != int64(0) || status["fellThrough"].(map[string]int64)[tc.fell] != 1 {
					t.Errorf("%v", status)
				}
				if tc.gone != (len(told) == 1 && told[0] == keptFilmPath) {
					t.Errorf("told of %q", told)
				}
				if res != nil && vault.KeyOf(res.Release) == vault.Key(held.VaultKey) && tc.gone {
					t.Error("it plays all the same")
				}
				return
			}
			if err != nil || res == nil || status["served"] != int64(1) || vault.KeyOf(res.Release) != vault.Key(held.VaultKey) || len(told) != 0 {
				t.Fatalf("%v, %v, told of %q", err, status, told)
			}
			doc, err := nzb.Parse(res.NZB)
			if err != nil || len(doc.Files) != 1 || doc.Files[0].Segments[0].MessageID != "one@x" {
				t.Fatalf("%s, %v", res.NZB, err)
			}
			if named := doc.MetaValue(nzb.MetaMember); named != "" != tc.pack || tc.pack && named != keptFilmPath {
				t.Errorf("names %q", named)
			}
		})
	}
}

// Before its home release the NZB that a film is kept with passes, and no other.
func TestKeptNZBBeforeHomeRelease(t *testing.T) {
	for _, kept := range []bool{true, false} {
		setup := filmSetup()
		belowCutoff(&setup)
		early := *setup.title
		early.HomeVideoReleased = time.Now().Add(10 * 24 * time.Hour)
		setup.title = &early
		w := newKeptWorld(t, setup)
		held := w.keptPosting(false)
		if !kept {
			held.InfoHash = "nzb:" + strings.Repeat("c", 64)
		}
		if err := w.lib.MarkHealth(w.ctx, vault.Key(held.VaultKey), vault.HealthOK); err != nil {
			t.Fatal(err)
		}
		s := w.resolver(&held, &fakeIndexer{})
		s.keptCredentials = func() map[string]string { return map[string]string{keep.UsenetProvider: "set"} }
		res, err := w.play(s, w.ctx, webCaps(), nil)
		if plays := err == nil && res != nil && vault.KeyOf(res.Release) == vault.Key(held.VaultKey); plays != kept {
			t.Errorf("kept %v, plays %v: %v", kept, plays, keptSignature(s, res, err))
		}
	}
}
