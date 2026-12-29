package debrid

import (
	"net/http"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// An item is a Keep add's own only by the id the provider gave its request:
// a request that got no answer, or the answer that the account has the
// torrent already, names no item, whatever has the hash on the account, and
// its claim names none either. "Already there" is an answer: nothing was
// added, the release may be tried again at a set time, and until then
// nothing more is sent for it. An unanswered add stays unconfirmed.
func TestKeepUnnamedAdd(t *testing.T) {
	duplicate := map[string]struct {
		status int
		body   string
	}{
		"realdebrid": {http.StatusConflict, `{"error":"torrent_already_active","error_code":33}`},
		"alldebrid":  {http.StatusOK, `{"status":"error","error":{"code":"MAGNET_PROCESSING","message":"processing"}}`},
		"torbox":     {http.StatusBadRequest, `{"success":false,"error":"DUPLICATE_ITEM","detail":"exists","data":null}`},
	}
	for kind, answer := range duplicate {
		for _, listed := range []bool{false, true} {
			for _, lost := range []bool{false, true} {
				name := kind + ", already there"
				if lost {
					name = kind + ", no answer"
				}
				if listed {
					name += ", another item listed"
				}
				t.Run(name, func(t *testing.T) {
					f := newLifecycle(t, kind, "ready")
					intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
						if endpointClass(apiRequest{method: r.Method, path: r.URL.Path, query: r.URL.Query()}) != "add" {
							return false
						}
						f.adds.Add(1)
						f.listed.Store(listed) // another add's, of the same moment
						if lost {
							if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
								_ = conn.Close()
							}
							return true
						}
						w.WriteHeader(answer.status)
						_, _ = w.Write([]byte(answer.body))
						return true
					})
					s := keepAll(f.service(store.OpenTest(t), nil))
					id := s.active()[0].config().ID
					add := func() (KeepReceipt, error) {
						return s.AcquireForKeep(t.Context(), id, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
					}
					r, err := add()
					if !r.Sent || r.ItemID != "" || r.QueueID != "" || f.adds.Load() != 1 {
						t.Fatalf("receipt %+v after %d adds, %v", r, f.adds.Load(), err)
					}
					want := KeepRejected
					if lost {
						want = KeepUncertain
					}
					if r.Outcome != want || KeepHeld(err) == lost {
						t.Fatalf("outcome %q, %v", r.Outcome, err)
					}
					if lost {
						return
					}
					flushClaims(t, s.claims)
					c, ok, cerr := s.ReadKeepClaim(t.Context(), r.ClaimID, claimTestInstall, id, r.CredentialFP, testHash)
					if cerr != nil || !ok || !c.Held || c.ItemID != "" || c.QueueID != "" {
						t.Fatalf("claim %+v, %v, %v", c, ok, cerr)
					}
					if listed {
						return // a finished item of the hash is used, without an add
					}
					again, err := add()
					if again.Sent || f.adds.Load() != 1 || KeepPreSendOf(err) != KeepPreSendHeld || !core.SourceRetryAt(err).After(f.clock.now()) {
						t.Fatalf("again: receipt %+v after %d adds, %v", again, f.adds.Load(), err)
					}
					f.clock.add(answerHoldTTL + time.Second)
					if again, err = add(); !again.Sent || f.adds.Load() != 2 {
						t.Fatalf("after its time: receipt %+v after %d adds, %v", again, f.adds.Load(), err)
					}
				})
			}
		}
	}
}
