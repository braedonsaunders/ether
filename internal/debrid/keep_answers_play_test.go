package debrid

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// What an account answers to a Keep add changes nothing for a Play of the
// same torrent, except what is true whoever asks: an item the add made is on
// the account, and an add that is not finished or that nobody answered holds
// the torrent for what is left of the send window, just under 3 minutes. One
// row per answer Real-Debrid can give to an add, and "already there" on every
// provider that says so.
func TestKeepAnswersLeavePlayAlone(t *testing.T) {
	type row struct {
		kind, name string
		status     int
		body       string
		want       string // the answer Play finds for the torrent
	}
	rd := func(name string, status, code int, want string) row {
		return row{"realdebrid", name, status, fmt.Sprintf(`{"error":"answer","error_code":%d}`, code), want}
	}
	rows := []row{
		{"realdebrid", "created", http.StatusCreated, `{"id":"77","uri":"https://provider.invalid/77"}`, answerPending},
		{"realdebrid", "no id", http.StatusCreated, `{}`, answerReconcile},
		{"realdebrid", "lost", 0, "", answerReconcile},
		{"alldebrid", "already there", http.StatusOK, `{"status":"error","error":{"code":"MAGNET_PROCESSING","message":"processing"}}`, ""},
		{"torbox", "already there", http.StatusBadRequest, `{"success":false,"error":"DUPLICATE_ITEM","detail":"exists","data":null}`, ""},
		rd("already there", http.StatusConflict, 33, ""),
		rd("account refused", http.StatusForbidden, 9, ""),
		rd("too many active", http.StatusForbidden, 21, ""),
		rd("too many requests", http.StatusTooManyRequests, 34, ""),
		rd("not found", http.StatusNotFound, 7, ""),
		rd("not allowed", http.StatusForbidden, 28, ""),
		rd("infringing", http.StatusUnavailableForLegalReasons, 35, ""),
		rd("too big", http.StatusBadRequest, 29, ""),
		rd("invalid", http.StatusBadRequest, 30, ""),
		rd("not understood", http.StatusBadRequest, 2, answerReconcile),
		rd("unavailable", http.StatusServiceUnavailable, 25, answerReconcile),
		rd("no code", http.StatusInternalServerError, 0, answerReconcile),
	}
	for _, r := range rows {
		for _, listed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, %s, another item listed %v", r.kind, r.name, listed), func(t *testing.T) {
				f := newLifecycle(t, r.kind, "pending")
				intercept(t, f, func(w http.ResponseWriter, req *http.Request) bool {
					if endpointClass(apiRequest{method: req.Method, path: req.URL.Path, query: req.URL.Query()}) != "add" {
						return false
					}
					f.adds.Add(1)
					f.listed.Store(listed)
					if r.status == 0 {
						if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
							_ = conn.Close()
						}
						return true
					}
					w.WriteHeader(r.status)
					_, _ = w.Write([]byte(r.body))
					return true
				})
				s := keepAll(f.service(store.OpenTest(t), nil))
				e := s.active()[0]
				before := playState(t, s, f.clock.now(), testHash)
				_, err := s.AcquireForKeep(t.Context(), e.config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
				if f.adds.Load() != 1 {
					t.Fatalf("%d adds sent: %v", f.adds.Load(), err)
				}
				a := e.api.answer(context.WithoutCancel(t.Context()), answerKey{hash: testHash}, f.clock.now())
				if a.verdict != r.want || a.needsReconciliation() && a.expires.After(f.clock.now().Add(core.KeepSendWindow)) {
					t.Errorf("Play finds %q until %v, want %q (%v)", a.verdict, a.expires.Sub(f.clock.now()), r.want, err)
				}
				if held := unresolvedSends(e, testHash) == 1; held != (r.want != "") && r.status != http.StatusTooManyRequests {
					t.Errorf("the torrent is held: %v (%v)", held, err)
				}
				if after := playState(t, s, f.clock.now(), testHash); r.want == "" && after != before && r.status != http.StatusTooManyRequests {
					t.Errorf("Play's state changed (%v):\n before %s\n after  %s", err, before, after)
				}
			})
		}
	}

	// What an accepted add's item shows afterwards. It is true for Play too
	// when the provider had the time to serve the torrent and did not; an
	// item that ended, or was taken off as private, says nothing about the
	// provider's cache. (Torrin's answers are not remembered for Play, only
	// that the torrent is not cached.)
	const miss = "not cached"
	status := func(path, was, is string) func(string, string) string {
		return func(at, body string) string {
			if at != path {
				return body
			}
			return strings.Replace(body, was, is, 1)
		}
	}
	rdStatus := func(is string) func(string, string) string {
		return status("/torrents/info/77", `"status":"downloading"`, `"status":"`+is+`"`)
	}
	adStatus := func(is string) func(string, string) string {
		return status("/v4.1/magnet/status", `"statusCode":1`, `"statusCode":`+is)
	}
	adRefuses := func(code string) func(string, string) string {
		return func(at, body string) string {
			if at != "/v4/magnet/upload" {
				return body
			}
			return `{"status":"error","error":{"code":"` + code + `","message":"ended"}}`
		}
	}
	none := func(_, body string) string { return body }
	// The item has finished, and its files are not listed in full.
	unlisted := func(path, was string, answers ...func(string, string) string) func(string, string) string {
		return func(at, body string) string {
			for _, answer := range append(answers, status(path, was, "")) {
				body = answer(at, body)
			}
			return body
		}
	}
	tbReady := status("/torrents/mylist", `"download_present":false`, `"download_present":true,"download_finished":true`)
	for _, r := range []struct {
		kind, name string
		answer     func(path, body string) string
		private    bool   // seen private once it is added
		trial      string // what Play learns of a cached-only add,
		download   string // and of one that may download
	}{
		{kind: "realdebrid", name: "not ready", answer: none, trial: miss, download: miss},
		{kind: "realdebrid", name: "magnet_error", answer: rdStatus("magnet_error")},
		{kind: "realdebrid", name: "error", answer: rdStatus("error")},
		{kind: "realdebrid", name: "virus", answer: rdStatus("virus")},
		{kind: "realdebrid", name: "dead", answer: rdStatus("dead")},
		{kind: "realdebrid", name: "private", answer: rdStatus("waiting_files_selection"), private: true},
		{kind: "alldebrid", name: "not ready", answer: none, trial: miss, download: miss},
		{kind: "alldebrid", name: "no download", answer: adStatus("7")},
		{kind: "alldebrid", name: "too big", answer: adStatus("8")},
		{kind: "alldebrid", name: "internal error", answer: adStatus("9")},
		{kind: "alldebrid", name: "took too long", answer: adStatus("10")},
		{kind: "alldebrid", name: "gone", answer: adStatus("11")},
		{kind: "alldebrid", name: "no peer", answer: adStatus("15")},
		{kind: "alldebrid", name: "processing failed", answer: adRefuses("MAGNET_PROCESSING_FAILED")},
		{kind: "alldebrid", name: "no metadata", answer: adRefuses("MAGNET_CANT_BOOTSTRAP")},
		{kind: "alldebrid", name: "too long for metadata", answer: adRefuses("MAGNET_TOOK_TOO_LONG")},
		{kind: "alldebrid", name: "ready, no file", answer: unlisted("/v4/magnet/files", `{"n":"Film.mkv","s":2000000000,"l":"https://alldebrid.com/f/film"}`, adStatus("4"))},
		{kind: "alldebrid", name: "ready, a file without a name", answer: unlisted("/v4/magnet/files", "Film.mkv", adStatus("4"))},
		{kind: "torbox", name: "not ready", answer: none, trial: miss, download: miss},
		{kind: "torbox", name: "ready, no file", answer: unlisted("/torrents/mylist", `{"id":1,"name":"Film.mkv","size":2000000000}`, tbReady)},
		{kind: "torbox", name: "ready, a file without a name", answer: unlisted("/torrents/mylist", "Film.mkv", tbReady)},
		{kind: "offcloud", name: "not ready", answer: none, trial: miss, download: miss},
		{kind: "offcloud", name: "ready, no file", answer: unlisted("/cloud/explore/77", `{"id":"1","path":"Film.mkv","size":2000000000,"url":"https://cdn.example/film"}`, status("/cloud/status", "downloading", "downloaded"))},
		{kind: "offcloud", name: "ready, a file without a name", answer: unlisted("/cloud/explore/77", "Film.mkv", status("/cloud/status", "downloading", "downloaded"))},
		{kind: "offcloud", name: "error", answer: status("/cloud/status", "downloading", "error")},
		{kind: "offcloud", name: "canceled", answer: status("/cloud/status", "downloading", "canceled")},
		{kind: "torrin", name: "not ready", answer: none, trial: miss, download: miss},
		{kind: "torrin", name: "failed", answer: status("/api/jobs", "queued", "failed")},
		{kind: "torrin", name: "evicted", answer: status("/api/jobs", "queued", "evicted")},
	} {
		for _, download := range []bool{false, true} {
			if r.private && download {
				continue // stays on the account: its selection stops
			}
			t.Run(fmt.Sprintf("%s, item %s, download %v", r.kind, r.name, download), func(t *testing.T) {
				f := newLifecycle(t, r.kind, "cleanup")
				f.cached.Store(true)
				private := false
				intercept(t, f, func(w http.ResponseWriter, req *http.Request) bool {
					rec := httptest.NewRecorder()
					f.ServeHTTP(rec, req)
					private = private || r.private && endpointClass(apiRequest{method: req.Method, path: req.URL.Path, query: req.URL.Query()}) == "add"
					maps.Copy(w.Header(), rec.Header())
					w.Header().Del("Content-Length")
					w.WriteHeader(rec.Code)
					_, _ = io.WriteString(w, r.answer(req.URL.Path, rec.Body.String()))
					return true
				})
				s := keepAll(f.service(store.OpenTest(t), nil))
				e := s.active()[0]
				rcpt, err := s.AcquireForKeep(t.Context(), e.config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: download,
					Content: func(context.Context) (KeepContent, error) { return KeepContent{Private: private}, nil }}))
				if f.adds.Load() != 1 || err == nil {
					t.Fatalf("%d adds sent: %v", f.adds.Load(), err)
				}
				want := r.trial
				if download {
					want = r.download
				}
				if st, rerr := s.readKeepState(t.Context(), e); strings.HasPrefix(r.name, "ready") && (rerr != nil || st.Rung != 0 || st.Refusals != 0 || rcpt.Outcome != KeepPending) {
					t.Errorf("the add is %s (%v), refusals %+v, %v", rcpt.Outcome, err, st, rerr)
				}
				a := e.api.answer(context.WithoutCancel(t.Context()), answerKey{hash: testHash}, f.clock.now())
				if known := s.KnownUncached(testHash); known != (want != "") {
					t.Errorf("Play knows the torrent as not cached: %v, want %v (%v)", known, want != "", err)
				}
				if want == "" && a.verdict != "" || want != "" && a.verdict != answerCold && a.verdict != answerPending && r.kind != "torrin" {
					t.Errorf("Play finds %q, want %q (%v)", a.verdict, want, err)
				}
			})
		}
	}
	// A private torrent is only sent where it is cached. A provider that does
	// not know is not one that said no.
	t.Run("private, cache unknown", func(t *testing.T) {
		f := newLifecycle(t, "torrin", "ready")
		intercept(t, f, func(w http.ResponseWriter, req *http.Request) bool {
			if req.URL.Path == "/api/availability" {
				_, _ = io.WriteString(w, "{}")
				return true
			}
			return false
		})
		s := keepAll(f.service(store.OpenTest(t), nil))
		rel := keepFilm()
		rel.Private = true
		t.Cleanup(core.ForgetPrivateHashes)
		_, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: rel}))
		if f.adds.Load() != 0 || err == nil || s.KnownUncached(testHash) {
			t.Fatalf("%d adds, Play knows the torrent as not cached: %v (%v)", f.adds.Load(), s.KnownUncached(testHash), err)
		}
	})
}
