package debrid

import (
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// Renewing a held link is the open again: the same reads of the same item,
// and the same refusals, whichever path asks for the renewal. A change on
// the account after the open renews nothing.
func TestHeldRenewalIsTheOpen(t *testing.T) {
	paths := map[string]func(*Service, Payload) (Payload, error){
		"refresh": func(s *Service, p Payload) (Payload, error) { return s.Refresh(t.Context(), p, true) },
		"dead host": func(s *Service, p Payload) (Payload, error) {
			return s.relinkWithValidation(t.Context(), s.entryByID(p.Provider), p, func(Payload) error { return nil })
		},
	}
	for _, fx := range heldFixtures() {
		for _, sc := range []string{"ready", "gone", "other hash", "other id", "file not in item", "size differs", "downloading", "selection differs", "zipped", "unlinked twin", "link size differs", "expired link", "in part", "outage"} {
			for path, renew := range paths {
				t.Run(fx.kind+"/"+sc+"/"+path, func(t *testing.T) {
					if why, ok := fx.skip[sc]; ok {
						t.Skip(why)
					}
					allowed := heldOnce(fx.allowed)
					for req := range allowed {
						allowed[req] = 2 // the open, then the renewal
					}
					answers := fx.answers(heldScenario("ready"), "ready")
					var opened, renewed []string
					sent := &opened
					s, e, _ := heldTestService(t, fx.kind, allowed, answers, func(r *http.Request) bool {
						*sent = append(*sent, r.Method+" "+r.URL.Path)
						return false
					})
					rel, item := heldRelease()
					item.ProviderID, item.CredentialFP = e.config().ID, e.accountFP()
					data, err := s.OpenHeld(t.Context(), rel, item)
					if err != nil {
						t.Fatal(err)
					}
					p, err := DecodePayload(data)
					if err != nil {
						t.Fatal(err)
					}
					switch sc {
					case "in part":
						for req, a := range answers {
							answers[req] = lookupAnswer{http.StatusPartialContent, a.body}
						}
					case "outage":
						clear(answers)
					default:
						maps.Copy(answers, fx.answers(heldScenario(sc), sc))
					}
					sent = &renewed
					out, err := renew(s, p)
					if sc == "ready" {
						if err != nil || !slices.Equal(opened, renewed) {
							t.Fatalf("renewed by %q, opened by %q: %v", renewed, opened, err)
						}
						if out.URL == "" || !out.Held || out.TorrentID != p.TorrentID || out.Path != p.Path || out.Size != p.Size || out.HeldAccount != p.HeldAccount {
							t.Errorf("renewed as %+v", out)
						}
						return
					}
					if !errors.Is(err, core.ErrSourceUnavailable) || !errors.Is(err, ErrHeldUnavailable) {
						t.Fatalf("renewed: %v", err)
					}
					if len(s.known) != 0 || len(s.payloadMeta) != 0 {
						t.Errorf("stored %v %v", s.known, s.payloadMeta)
					}
					// Only the provider failing counts towards the account's pause.
					if failed := e.failures > 0; failed != (sc == "outage") {
						t.Errorf("%d failures of the account", e.failures)
					}
				})
			}
		}
	}
}

// A renewal chooses the file again as the open did, with everything the
// chooser read then. The provider's list has changed: Keep would not bind the
// recorded file from it any more, so its link is not renewed, although the
// file is still there under its path and size.
func TestHeldRenewalChoosesAgain(t *testing.T) {
	title := &core.Title{Type: core.TypeEpisode, Season: 1, Episode: 1}
	for _, tc := range []struct {
		name, path string
		target     *core.ReleaseTarget
		release    string
		chosenAs   string // the release name the file was chosen under
		title      *core.Title
		more       string // the file that came later; none: nothing changed
		ok         bool
		seasons    []int // of a payload stored before the name was; it has no name
	}{
		{"nothing changed", heldPath, &core.ReleaseTarget{Season: 1, Episode: 1}, "Show.S01E01.1080p", "", title, "", true, nil},
		{"a second copy, target by episode", heldPath, &core.ReleaseTarget{Season: 1, Episode: 1}, "Show.S01E01.1080p", "", title, "Other/Show.S01E01.mkv", false, nil},
		{"a second copy, episode from the title", heldPath, &core.ReleaseTarget{}, "Show.S01.1080p", "", title, "Other/Show.S01E01.mkv", false, nil},
		{"a second copy, the exact file asked", heldPath, &core.ReleaseTarget{ExactFile: heldPath}, "Show.S01E01.1080p", "", title, "Other/Show.S01E01.mkv", true, nil},
		{"another episode", heldPath, &core.ReleaseTarget{Season: 1, Episode: 1}, "Show.S01.1080p", "", title, "Show/Show.S01E02.mkv", true, nil},
		{"season from the release's name", "Show/E01.mkv", &core.ReleaseTarget{Season: 1, Episode: 1}, "Show.S01.1080p", "", title, "Show/E02.mkv", true, nil},
		{"season from the name it was chosen under", "Show/E01.mkv", &core.ReleaseTarget{Season: 1, Episode: 1}, "Show", "Show.S01.1080p", title, "Show/E02.mkv", true, nil},
		{"stored with the release's seasons", "Show/E01.mkv", &core.ReleaseTarget{Season: 1, Episode: 1}, "Show", "Show.S01.1080p", title, "Show/E02.mkv", true, []int{1}},
		{"stored with seasons the name does not say", "Show/E01.mkv", &core.ReleaseTarget{Season: 1, Episode: 1}, "Show.S02", "Show.S01.1080p", title, "Show/E02.mkv", true, []int{1}},
		{"stored with the seasons of a pack", "Show/E01.mkv", &core.ReleaseTarget{Season: 1, Episode: 1}, "Show.S01", "Show.S01.1080p", title, "", false, []int{1, 2}},
		{"stored without seasons", "Show/E01.mkv", &core.ReleaseTarget{Season: 1, Episode: 1}, "Show", "Show.S01.1080p", title, "", false, []int{}},
	} {
		for _, fx := range heldFixtures() {
			t.Run(fx.kind+"/"+tc.name, func(t *testing.T) {
				allowed := heldOnce(fx.allowed)
				for req := range allowed {
					allowed[req] = 2
				}
				it := heldScenario("ready")
				it.files[0].path = tc.path
				answers := fx.answers(it, "ready")
				s, e, _ := heldTestService(t, fx.kind, allowed, answers, nil)
				rel, item := heldRelease()
				rel.Name, rel.Target, item.ReleaseName = tc.release, tc.target, tc.chosenAs
				item.ProviderID, item.CredentialFP, item.Path, item.Title = e.config().ID, e.accountFP(), tc.path, tc.title
				data, err := s.OpenHeld(t.Context(), rel, item)
				if err != nil {
					t.Fatal(err)
				}
				p, _ := DecodePayload(data)
				if tc.seasons != nil {
					p.HeldChoice.Name, p.HeldChoice.Seasons = "", tc.seasons
				}
				if tc.more != "" {
					it.files = append(it.files, heldFileSpec{"3", tc.more, heldSize, true, false, "100"})
					maps.Copy(answers, fx.answers(it, "ready"))
				}
				out, err := s.Refresh(t.Context(), p, true)
				if tc.ok && (err != nil || out.Path != p.Path) || !tc.ok && !errors.Is(err, errHeldNotChosen) {
					t.Fatalf("renewed %q: %v", out.Path, err)
				}
			})
		}
	}
}

// A held payload that does not say what its file was chosen by renews
// nothing and asks nothing.
func TestHeldRenewalNeedsItsChoice(t *testing.T) {
	fx := heldFixtures()[0]
	s, e, requests := heldTestService(t, fx.kind, nil, nil, nil)
	p := Payload{Held: true, HeldAccount: e.accountFP(), Provider: e.config().ID, Kind: fx.kind, TorrentID: "7", InfoHash: testHash, Path: heldPath, Size: heldSize}
	if _, err := s.Refresh(t.Context(), p, true); !errors.Is(err, core.ErrSourceUnavailable) || requests.Load() != 0 {
		t.Fatalf("%d requests: %v", requests.Load(), err)
	}
}

// The host of the old link being paused does not hold a renewal back: the new
// link may be on another. A paused account does, and so does a new link whose
// own host is paused.
func TestHeldRenewalPausedHost(t *testing.T) {
	for _, fx := range heldFixtures() {
		for _, tc := range []struct {
			name   string
			paused func(raw string) bool
			ok     bool
			asked  bool
		}{
			{"the old link's host", func(raw string) bool { return strings.Contains(raw, "old.invalid") }, true, true},
			{"the new link's host", func(raw string) bool { return strings.Contains(raw, "cdn.") }, false, true},
			{"the account", func(string) bool { return true }, false, false},
		} {
			t.Run(fx.kind+"/"+tc.name, func(t *testing.T) {
				allowed := heldOnce(fx.allowed)
				for req := range allowed {
					allowed[req] = 2
				}
				s, e, requests := heldTestService(t, fx.kind, allowed, fx.answers(heldScenario("ready"), "ready"), nil)
				rel, item := heldRelease()
				item.ProviderID, item.CredentialFP = e.config().ID, e.accountFP()
				data, err := s.OpenHeld(t.Context(), rel, item)
				if err != nil {
					t.Fatal(err)
				}
				p, _ := DecodePayload(data)
				p.URL = "https://old.invalid/f"
				s.mediaPaused = func(_, raw string) error {
					if tc.paused(raw) {
						return core.ErrSourceUnavailable
					}
					return nil
				}
				opened := requests.Load()
				out, err := s.Refresh(t.Context(), p, true)
				if (err == nil) != tc.ok || tc.ok && !strings.Contains(out.URL, "cdn.") || (requests.Load() > opened) != tc.asked {
					t.Fatalf("%d requests, link %q: %v", requests.Load()-opened, out.URL, err)
				}
			})
		}
	}
}

// What a provider says about one kept item or its link, however odd, however
// often and with whatever status, never pauses the account for everything
// else. An answer that says nothing about them does when the provider failed:
// no answer, a server error, a refused sign-in or the rate limit.
func TestHeldRenewalAndTheAccountsPause(t *testing.T) {
	const lost = -1 // the connection breaks
	// Each provider's own words for a file or link that is not there, and for
	// one it refuses. Torrin has no words for either.
	missing := map[string]string{
		config.DebridRealDebrid: `{"error":"unavailable_file","error_code":24}`,
		config.DebridAllDebrid:  `{"status":"error","error":{"code":"LINK_DOWN","message":"x"}}`,
		config.DebridTorBox:     `{"success":false,"error":"ITEM_NOT_FOUND","detail":"x"}`,
		config.DebridDebridLink: `{"success":false,"error":"fileNotFound"}`,
	}
	refused := map[string]string{
		config.DebridRealDebrid: `{"error":"infringing_file","error_code":35}`,
		config.DebridAllDebrid:  `{"status":"error","error":{"code":"LINK_INFRINGING_FILE","message":"x"}}`,
		config.DebridDebridLink: `{"success":false,"error":"infringingFile"}`,
	}
	for _, tc := range []struct {
		name   string
		answer lookupAnswer
		pauses bool
		words  map[string]string // the answer's body on each kind
	}{
		{"not JSON", lookupAnswer{200, `<html>`}, false, nil},
		{"empty", lookupAnswer{200, `{}`}, false, nil},
		{"nothing", lookupAnswer{204, ``}, false, nil},
		{"in part", lookupAnswer{206, `{}`}, false, nil},
		{"another type", lookupAnswer{200, `[7]`}, false, nil},
		{"bare 404", lookupAnswer{404, `not here`}, false, nil},
		{"bare 410", lookupAnswer{410, `{}`}, false, nil},
		{"bad request", lookupAnswer{400, `{}`}, false, nil},
		{"a redirect", lookupAnswer{302, ``}, false, nil},
		{"server error", lookupAnswer{500, `{}`}, true, nil},
		{"gateway error", lookupAnswer{502, `<html>`}, true, nil},
		{"unavailable", lookupAnswer{503, `{}`}, true, nil},
		{"no answer", lookupAnswer{lost, ``}, true, nil},
		{"sign-in refused", lookupAnswer{401, `{}`}, true, nil},
		{"rate limit", lookupAnswer{429, `{}`}, true, nil},
		{"not there, in its own words", lookupAnswer{status: 503}, false, missing},
		{"refused, in its own words", lookupAnswer{status: 503}, false, refused},
	} {
		for _, fx := range heldFixtures() {
			answer := tc.answer
			if tc.words != nil {
				if answer.body = tc.words[fx.kind]; answer.body == "" {
					continue
				}
			}
			for req := range fx.allowed {
				path, _, _ := strings.Cut(req, "?")
				path = strings.Join(strings.Fields(path)[:2], " ")
				t.Run(fx.kind+"/"+req+"/"+tc.name, func(t *testing.T) {
					allowed := heldOnce(fx.allowed)
					for req := range allowed {
						allowed[req] = 4
					}
					answers := fx.answers(heldScenario("ready"), "ready")
					if _, ok := answers[path]; !ok {
						t.Fatalf("no answer to %q", path)
					}
					s, e, requests := heldTestService(t, fx.kind, allowed, answers, nil)
					rel, item := heldRelease()
					item.ProviderID, item.CredentialFP = e.config().ID, e.accountFP()
					data, err := s.OpenHeld(t.Context(), rel, item)
					if err != nil {
						t.Fatal(err)
					}
					p, _ := DecodePayload(data)
					answers[path] = answer
					paused := func() bool { return e.failures > 0 || e.blocked(s.now()) != nil }
					opened := requests.Load()
					for n := range 3 {
						if _, err := s.Refresh(t.Context(), p, true); err == nil {
							t.Fatal("renewed")
						}
						if requests.Load() == opened {
							t.Fatal("nothing was asked")
						}
						if paused() != tc.pauses {
							t.Fatalf("after %d renewals: %d failures, %v", n+1, e.failures, e.blocked(s.now()))
						}
					}
				})
			}
		}
	}
}

// A renewal passes the open's gate too: what refuses the item meanwhile
// refuses its renewal before the provider is asked.
func TestHeldRenewalGate(t *testing.T) {
	for _, fx := range heldFixtures() {
		for name, change := range map[string]func(*Service, *entry, Payload){
			"removal of the item registered": func(s *Service, e *entry, p Payload) {
				s.pendingRemovals = map[removalKey]*pendingRemoval{{account: e.accountFP(), id: p.TorrentID}: {}}
			},
			"other credentials": func(s *Service, _ *entry, p Payload) {
				replaceHeldAccount(s, p.Provider, heldOtherKey)
			},
		} {
			t.Run(fx.kind+"/"+name, func(t *testing.T) {
				s, e, requests := heldTestService(t, fx.kind, heldOnce(fx.allowed), fx.answers(heldScenario("ready"), "ready"), nil)
				rel, item := heldRelease()
				item.ProviderID, item.CredentialFP = e.config().ID, e.accountFP()
				data, err := s.OpenHeld(t.Context(), rel, item)
				if err != nil {
					t.Fatal(err)
				}
				p, _ := DecodePayload(data)
				opened := requests.Load()
				change(s, e, p)
				if _, err := s.Refresh(t.Context(), p, true); !errors.Is(err, core.ErrSourceUnavailable) || requests.Load() != opened {
					t.Fatalf("renewed with %d requests: %v", requests.Load()-opened, err)
				}
			})
		}
	}
}

// TorBox media links carry the account's token, which Ether keeps out of the
// payload and fills in itself. A kept file's payload names the host that link
// was issued for as an ordinary one does, or Ether would not serve it; a
// renewal names its own link's host.
func TestHeldTorBoxTokenLink(t *testing.T) {
	var fx heldFixture
	for _, f := range heldFixtures() {
		if f.kind == config.DebridTorBox {
			fx = f
		}
	}
	// Ether takes the token only out of answers of TorBox's own API.
	onAPI := func(req string) string {
		return strings.Replace(req, " /", " "+strings.TrimPrefix(torBoxBase, "https://api.torbox.app")+"/", 1)
	}
	link := onAPI("GET /torrents/requestdl")
	answer := func(host string) lookupAnswer {
		return lookupAnswer{http.StatusOK, `{"success":true,"data":"https://` + host + `/file?token=` + testKey + `"}`}
	}
	allowed, answers := map[string]int{}, map[string]lookupAnswer{}
	for req := range heldOnce(fx.allowed) {
		allowed[onAPI(req)] = 2 // the open, then the renewal
	}
	for req, a := range fx.answers(heldScenario("ready"), "ready") {
		answers[onAPI(req)] = a
	}
	s, e, _ := heldTestService(t, fx.kind, allowed, answers, nil)
	e.p.(*torBox).opts.BaseURL = torBoxBase
	s.opts.ProviderLinkKey = []byte("installation key")
	check := func(p Payload, host string) {
		t.Helper()
		if p.URL != "https://"+host+"/file?token=" || p.TorBoxTokenHost != host {
			t.Errorf("link %q of host %q, want one of %q without the token", p.URL, p.TorBoxTokenHost, host)
		}
		if !s.hasProviderLinkProof(p) || !s.safeProviderPayloadLinks(p) {
			t.Error("Ether would not serve the link")
		}
	}

	rel, item := heldRelease()
	item.ProviderID, item.CredentialFP = e.config().ID, e.accountFP()
	answers[link] = answer("first.tb-cdn.io")
	data, err := s.OpenHeld(t.Context(), rel, item)
	if err != nil {
		t.Fatal(err)
	}
	p, err := DecodePayload(data)
	if err != nil {
		t.Fatal(err)
	}
	check(p, "first.tb-cdn.io")

	answers[link] = answer("second.tb-cdn.st")
	if p, err = s.Refresh(t.Context(), p, true); err != nil {
		t.Fatal(err)
	}
	check(p, "second.tb-cdn.st")
}
