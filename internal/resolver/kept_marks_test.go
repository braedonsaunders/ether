package resolver

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/vault"
)

type allThere struct{}

func (allThere) VerifyArticles(context.Context, []string, []string) (bool, error) { return true, nil }

// Every mark there is against everything that reads one before a release is used: for a
// file that Keep is bound to, for another kept file of the same post, and for the
// release of the post itself. A kept file goes by the owner's marks and its own.
func TestMarksOfAPost(t *testing.T) {
	const another = "The.Signal.1999.Extended.1080p.mkv"
	w := newKeptWorld(t, filmSetup())
	held := w.keptPosting(true)
	rec, err := w.lib.Get(w.ctx, vault.Key(held.VaultKey))
	if err != nil {
		t.Fatal(err)
	}
	req := core.ResolveRequest{Title: w.title, Client: webCaps()}
	type used struct { // a release as it is used
		held    keep.Held
		rel     core.Release
		payload []byte
		ctx     context.Context
	}
	uses := func(s *Service) map[string]used {
		out := map[string]used{}
		for name, file := range map[string]string{"kept": keptFilmPath, "another": another, "post": ""} {
			u := used{held: held, payload: rec.XML, ctx: w.ctx}
			rel, ok := s.keptRelease(w.ctx, s.searchRequest(w.ctx, w.title), held)
			if !ok {
				t.Fatal("no release")
			}
			if u.rel = rel; file != "" {
				if u.held.FilePath, u.rel.FileName = file, file; file == another {
					u.held.FileSize *= 2
				}
				if u.payload, ok = rec.MemberNZB(file); !ok {
					t.Fatal("no document")
				}
				u.ctx = context.WithValue(w.ctx, keptNZBKey{}, keptNZBFile{vault.Key(held.VaultKey), file})
			}
			out[name] = u
		}
		return out
	}
	runtime := func(r core.Release, file string) core.Release {
		r.FileName, r.RuntimeRejection = file, "too short"
		return r
	}
	missing := func(u used) validation {
		return validation{rel: u.rel, nzb: u.payload, healthChecked: true, err: core.ErrArticleMissing}
	}
	marks := []struct {
		name string
		mark func(s *Service, u map[string]used) error
		// Which of the readers below refuse it, in their order.
		kept, another, post string
	}{
		{"none", func(*Service, map[string]used) error { return nil }, "......", "......", "......"},
		{"a check of the post failed", func(s *Service, u map[string]used) error {
			s.recordFailedValidation(w.ctx, u["post"].rel, missing(u["post"]))
			return nil
		}, "......", "......", "xxxxx."},
		{"the post is marked as bad by itself", func(s *Service, u map[string]used) error {
			return s.MarkUnreadable(w.ctx, u["post"].rel, u["post"].payload, "broken")
		}, "......", "......", "xxxxxx"},
		{"the verdict cache", func(s *Service, u map[string]used) error {
			s.recordUsenetVerdict(u["post"].rel, u["post"].payload, false, "gone")
			return nil
		}, "......", "......", "..x.x."},
		{"the runtime of something else in it", func(s *Service, u map[string]used) error {
			return s.RejectRelease(w.ctx, w.title.Key, runtime(u["post"].rel, ""))
		}, "......", "......", "xxx.x."},
		{"blocked by the owner", func(s *Service, u map[string]used) error {
			_, err := s.Block(w.ctx, BlockRequest{ReleaseID: u["post"].rel.ID}, "no")
			return err
		}, "xxxxxx", "xxxxxx", "xxxxxx"},
		{"rejected for the title by the owner", func(s *Service, u map[string]used) error {
			return s.RejectRelease(w.ctx, w.title.Key, u["post"].rel)
		}, "xxx.x.", "xxx.x.", "xxx.x."},
		{"a check of the file failed", func(s *Service, u map[string]used) error {
			s.recordFailedValidation(w.ctx, u["kept"].rel, missing(u["kept"]))
			return nil
		}, "xxxxxx", "......", "......"},
		{"the file broke off", func(s *Service, u map[string]used) error {
			return s.MarkUnreadable(w.ctx, u["kept"].rel, u["kept"].payload, "broken")
		}, "xxxxxx", "......", "......"},
		{"the file broke off after a restart", func(s *Service, u map[string]used) error {
			return s.MarkUnreadable(w.ctx, u["kept"].rel, nil, "broken")
		}, "xxxxxx", "......", "......"},
		{"the runtime of the file", func(s *Service, u map[string]used) error {
			return s.RejectRelease(w.ctx, w.title.Key, runtime(u["kept"].rel, keptFilmPath))
		}, "xxx.x.", "......", "xxx.x."},
	}
	rank := func(s *Service, u used) []candidate {
		sreq := s.searchRequest(w.ctx, w.title)
		ranked, _, err := s.rankCandidatesLocal(u.ctx, req, sreq, s.ProfileFor(req.Client, nil), []core.Release{u.rel}, &Trace{}, "", false)
		if err != nil {
			t.Fatal(err)
		}
		return ranked
	}
	readers := []struct {
		name    string
		refuses func(s *Service, u used, before candidate) bool
	}{
		{"ranking", func(s *Service, u used, _ candidate) bool { return len(rank(s, u)) == 0 }},
		{"admission", func(s *Service, u used, before candidate) bool {
			return !s.keptAdmits(u.ctx, req, s.ProfileFor(req.Client, nil), before, u.held)
		}},
		{"check", func(s *Service, u used, _ candidate) bool {
			ctx := context.WithValue(u.ctx, observationTitleKey{}, w.title)
			v := s.validateOne(ctx, u.rel)
			return !v.healthy || v.err != nil
		}},
		{"verify", func(s *Service, u used, _ candidate) bool {
			return s.VerifyPlaybackResolution(w.ctx, &core.Resolution{Release: u.rel, NZB: u.payload, Title: w.title.Key}) != nil
		}},
		{"prepared", func(s *Service, u used, _ candidate) bool {
			return !s.preparedReadyValid(w.ctx, w.title.Key, u.rel, u.payload)
		}},
		{"resume", func(s *Service, u used, _ candidate) bool {
			if blocked, named := s.KeptFileBlocked(w.ctx, u.rel); named {
				return blocked
			}
			blocked, err := s.ReleaseBlocked(w.ctx, u.rel.ID)
			return blocked || err != nil
		}},
	}
	for _, m := range marks {
		got := map[string]string{}
		for _, r := range readers {
			for _, name := range []string{"kept", "another", "post"} {
				// A server of its own for each: some of them leave marks too.
				s := w.resolver(&held, failingIndexer{t})
				s.health, s.verifier = fakeHealth{}, allThere{}
				u := uses(s)
				before := rank(s, u[name])
				if len(before) != 1 {
					t.Fatal("not ranked without a mark")
				}
				if err := m.mark(s, u); err != nil {
					t.Fatal(m.name, err)
				}
				if r.refuses(s, u[name], before[0]) {
					got[name] += "x"
				} else {
					got[name] += "."
				}
				_ = s.Close()
			}
		}
		if got["kept"] != m.kept || got["another"] != m.another || got["post"] != m.post {
			t.Errorf("%s: kept %s, another %s, post %s, want %s, %s, %s", m.name, got["kept"], got["another"], got["post"], m.kept, m.another, m.post)
		}
	}
}

// The owner's own check that passes ends the mark of a file, and so does letting the
// post in again.
func TestOwnerEndsTheMarkOfAFile(t *testing.T) {
	w := newKeptWorld(t, filmSetup())
	held := w.keptPosting(true)
	s := w.resolver(&held, failingIndexer{t})
	rel, _ := s.keptRelease(w.ctx, s.searchRequest(w.ctx, w.title), held)
	rel.FileName = keptFilmPath
	for name, end := range map[string]func(){
		"a check":   func() { s.markVerifiedByOwner(w.ctx, rel, s.allVerificationKeys(rel)) },
		"let in":    func() { _, _ = s.Unblock(w.ctx, rel.ID) },
		"of others": nil,
	} {
		if err := s.MarkUnreadable(w.ctx, rel, nil, "broken"); err != nil {
			t.Fatal(err)
		}
		if blocked, named := s.KeptFileBlocked(w.ctx, rel); !blocked || !named {
			t.Fatal(name, "not marked")
		}
		if end == nil {
			s.markVerifiedByOwner(w.ctx, core.Release{ID: "another"}, []string{"another"})
		} else {
			end()
		}
		if blocked, _ := s.KeptFileBlocked(w.ctx, rel); blocked != (end == nil) {
			t.Errorf("%s: marked %v", name, blocked)
		}
	}
}
