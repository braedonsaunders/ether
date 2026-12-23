package debrid

import (
	"cmp"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

// An answer that carries the account's own key, or a link that cannot be
// read, is refused before anything uses it (guardProviderFiles,
// guardProviderURL, providerCredentialEcho). For Keep that is an answer it
// could not read: the item is neither gone nor failed, the release is not
// refused, nothing is deleted and nothing is added again.
func TestKeepRefusedAnswerIsUnknown(t *testing.T) {
	for _, kind := range keepAdding {
		for _, tc := range []struct {
			name, key, from, to string
			item                string
		}{
			{"the add's id", "77", "", "", ""},
			{"a file name", testKey, "Film.mkv", testKey + ".mkv", "77"},
			{"a link", testKey, `/film"`, "/" + testKey + `"`, "77"},
			{"a malformed link", testKey, `/film"`, `/%zz"`, "77"},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				f := newLifecycle(t, kind, "cleanup")
				f.key = tc.key
				s := func() *Service { // what is not ready is removed
					intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
						rec := httptest.NewRecorder()
						f.ServeHTTP(rec, r)
						for k, v := range rec.Header() {
							w.Header()[k] = v
						}
						w.WriteHeader(rec.Code)
						_, _ = w.Write([]byte(strings.ReplaceAll(rec.Body.String(), cmp.Or(tc.from, "none"), tc.to)))
						return true
					})
					return keepAll(f.service(store.OpenTest(t), nil))
				}()
				f.state.Store("ready")
				f.cached.Store(true)
				add := KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}
				for pass := range 2 {
					r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(add))
					flushClaims(t, s.claims)
					s.cleanups.Wait()
					if pass == 0 && (r.Outcome != KeepUncertain || r.ItemID != tc.item || !errors.Is(err, errProviderCredentialEcho) && !errors.Is(err, errMalformedProviderLink)) || r.Outcome == KeepFailed || r.Outcome == KeepRejected || r.Outcome == KeepReady ||
						err == nil || refusal(err) || errors.Is(err, ErrGone) || strings.Contains(err.Error(), testKey) || f.adds.Load() != 1 || f.removes.Load() != 0 {
						t.Errorf("pass %d: %v, item %q, %d adds, %d deletes: %v", pass, r.Outcome, r.ItemID, f.adds.Load(), f.removes.Load(), err)
					}
				}
			})
		}
		// A row whose id is the key may be the wanted item.
		for _, answer := range []string{"", "duplicate", "lost"} {
			if answer == "" && kind == config.DebridTorBox || answer == "duplicate" && kind != config.DebridTorBox && kind != config.DebridAllDebrid {
				continue
			}
			t.Run(kind+"/a listed id/"+answer, func(t *testing.T) {
				a := newFindAccount(t, kind, findRow{"88", testHash, "finished"})
				a.key, a.answer, a.late = "88", answer, answer != ""
				s := keepAll(a.service(store.OpenTest(t), nil))
				adds := int32(1)
				if answer == "" {
					adds = 0
				}
				for pass := range 2 { // a lost add is looked for on the second
					r, err := a.keep(s)
					if r.Outcome != KeepUncertain && r.Outcome != KeepUnsent || r.ItemID != "" || a.adds.Load() != adds || a.removes.Load() != 0 ||
						pass == 1 && !errors.Is(err, errProviderCredentialEcho) || refusal(err) || errors.Is(err, ErrGone) {
						t.Errorf("pass %d: %v, item %q, %d adds: %v", pass, r.Outcome, r.ItemID, a.adds.Load(), err)
					}
					a.clock.add(listTTL)
				}
			})
		}
	}
}

// The account's reading and an item's file list: nothing is shown, and
// nothing is proved missing.
func TestKeepRefusedReadingProvesNothing(t *testing.T) {
	id := testKey
	s, _ := obsService(t, []string{config.DebridRealDebrid}, func(_ string, r *http.Request) (int, string) {
		if strings.HasPrefix(r.URL.Path, "/torrents/info/") {
			return 200, `{"id":"5","hash":"` + testHash + `","status":"downloaded","files":[{"id":1,"path":"/` + testKey + `.mkv","bytes":9,"selected":1}],"links":["a"]}`
		}
		return 200, `[{"id":"` + id + `","hash":"` + testHash + `","status":"downloaded"}]`
	})
	read := func() Observation { return s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0] }
	if o := read(); !errors.Is(o.Err, errProviderCredentialEcho) || len(o.Rows) != 0 || o.CanProveAbsence() || o.CanShowPresence() {
		t.Errorf("rows %v, absence %t, presence %t: %v", o.Rows, o.CanProveAbsence(), o.CanShowPresence(), o.Err)
	}
	id = "5"
	o := read()
	if files, err := o.Files(keepReadContext(t.Context()), testHash, "5"); !errors.Is(err, errProviderCredentialEcho) || errors.Is(err, ErrGone) || len(files) != 0 {
		t.Errorf("files %v: %v", files, err)
	}
}
