package debrid

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// Scheduling targets a single listing entry. Its reading must carry the
// same authority, identity and lane as that entry in the full walk.
func TestKeepTargetAccount(t *testing.T) {
	kinds := append([]string{"plugin:fixture"}, config.DebridKinds...)
	for _, kind := range kinds {
		t.Run(kind, func(t *testing.T) {
			s, calls := obsService(t, kinds, nil)
			o := s.ObserveKeepAccount(t.Context(), "id-"+kind, obsClock)
			for name, n := range calls {
				if (n.Load() > 0) != (name == kind && slices.Contains(obsListingKinds, kind)) {
					t.Errorf("unexpected target %s (%d calls)", name, n.Load())
				}
			}
			if (o.MissingLookup() != nil) != (kind == config.DebridTorBox) {
				t.Error("wrong exact lookup authority")
			}
			if o.CanShowPresence() != slices.Contains(obsListingKinds, kind) || o.CanProveAbsence() != slices.Contains(obsAbsenceKinds, kind) {
				t.Fatalf("wrong authority, coverage %v", o.Coverage)
			}
		})
	}
}

func TestKeepInventoryReadingHook(t *testing.T) {
	s, _ := obsService(t, []string{"realdebrid"}, nil)
	var seen []Observation
	ctx := WithKeepReadings(t.Context(), obsClock, func(_ context.Context, o Observation) error { seen = append(seen, o); return nil })
	inv := s.KeepInventories(ctx)[0]
	inv.Refresh(ctx)
	s.ObserveKeepAccounts(ctx, obsClock)
	if len(seen) != 3 {
		t.Fatal("missing listing or refresh")
	}
	for _, o := range seen {
		if !o.CanShowPresence() || o.AccountFP != inv.Fingerprint || o.CredentialFP != inv.CredentialFP {
			t.Fatal("missing account identity")
		}
	}
}

// Only a current scheduled reading with both namespaces complete may
// check a missing torrent. A later reload also invalidates a saved lookup.
func TestKeepTargetProof(t *testing.T) {
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"scheduled", true}, {"unscheduled", false}, {"partial", false}, {"failed", false},
		{"queue incomplete", false}, {"error", false}, {"replaced", false}, {"no clock", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, calls := obsService(t, []string{config.DebridTorBox}, nil)
			ctx := t.Context()
			o := s.ObserveKeepAccount(ctx, "id-torbox", obsClock)
			lookup := o.MissingLookup()
			if lookup == nil {
				t.Fatal("missing exact check")
			}
			switch tc.name {
			case "unscheduled":
				o = s.ObserveKeepAccounts(ctx, obsClock)[0]
			case "partial":
				o.Coverage = CoveragePartial
			case "failed":
				o.Coverage = CoverageFailed
			case "queue incomplete":
				o.QueueRead = false
			case "error":
				o.Err = ErrTransport
			case "replaced":
				old := s.entries[0]
				s.entries[0] = newEntry(old.config(), 4)
				s.entries[0].p = old.p
				before := calls[config.DebridTorBox].Load()
				if got := lookup(ctx, "1"); got.Answer != KeepUnknown || calls[config.DebridTorBox].Load() != before {
					t.Fatal("stale lookup")
				}
			case "no clock":
				o = s.ObserveKeepAccount(ctx, "id-torbox", nil)
			}
			if (o.MissingLookup() != nil) != tc.want || o.CanProveAbsence() {
				t.Fatalf("lookup=%t, listing authority=%t", o.MissingLookup() != nil, o.CanProveAbsence())
			}
		})
	}
}

// Every successful page must be a whole HTTP 200 to authorize a
// negative. Valid rows of a partial listing still confirm sightings; an
// answer about one item in part says nothing.
func TestKeepTargetHTTP(t *testing.T) {
	for _, tc := range []struct {
		kind, path, body string
		status           int
	}{
		{config.DebridRealDebrid, "/torrents", `[{"id":"1","hash":"` + testHash + `","status":"downloaded"}]`, 206},
		{config.DebridAllDebrid, "/v4.1/magnet/status", `{"status":"success","data":{"magnets":[{"id":1,"hash":"` + testHash + `","statusCode":4}]}}`, 201},
		{config.DebridTorBox, tbListPath, tbList(tbRow("1", testHash, "cached")), 206},
		{config.DebridTorBox, tbQueuePath, `[]`, 202},
		{config.DebridTorBox, tbQueuePath, " ", 200},
	} {
		t.Run(tc.kind+tc.path+http.StatusText(tc.status), func(t *testing.T) {
			s, _ := obsService(t, []string{tc.kind}, func(_ string, r *http.Request) (int, string) {
				if r.URL.Path == tc.path {
					return tc.status, tc.body
				}
				if r.URL.Path == tbListPath {
					return 200, tbList(tbRow("1", testHash, "cached"))
				}
				return 200, ""
			})
			o := s.ObserveKeepAccount(t.Context(), "id-"+tc.kind, obsClock)
			if !o.CanShowPresence() || len(o.Rows) != 1 || o.CanProveAbsence() || o.MissingLookup() != nil {
				t.Fatalf("coverage=%v rows=%d absence=%v lookup=%v", o.Coverage, len(o.Rows), o.CanProveAbsence(), o.MissingLookup() != nil)
			}
		})
	}
}

func TestKeepTargetLookupHTTP(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		want     KeepAnswer
		complete bool
	}{
		{"partial positive", 206, `{"success":true,"data":` + tbRow("1", testHash, "cached") + `}`, KeepUnknown, false},
		{"truncated success", 200, `{"success":true,"data":`, KeepUnknown, false},
		{"cut 404", 404, cutBody + `{"success":false,"error":"ITEM_NOT_FOUND","data":null}`, KeepUnknown, false},
		{"unknown ID", 422, `{"error":"VALIDATION_ERROR"}`, KeepUnknown, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			answers := map[string]lookupAnswer{
				"/user/me":  {200, obsAccounts["/user/me"]},
				tbQueuePath: {200, obsEmpty[tbQueuePath]},
				tbListPath:  {200, obsEmpty[tbListPath]},
			}
			s, _, _ := lookupService(t, config.DebridTorBox, answers)
			o := s.ObserveKeepAccount(t.Context(), "id-torbox", obsClock)
			answers[tbListPath] = lookupAnswer{tc.status, tc.body}
			lookup := o.MissingLookup()
			if lookup == nil {
				t.Fatal("missing lookup")
			}
			if got := lookup(t.Context(), "1"); got.Answer != tc.want || (o.MissingLookup() != nil) != tc.complete {
				t.Fatalf("answer=%v complete=%v", got.Answer, o.MissingLookup() != nil)
			}
		})
	}
}

// Ordinary Play passes the original status and body through to the adapter.
func TestKeepOrdinaryResponseParity(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
	}{
		{200, "[]"}, {201, "[]"}, {204, ""}, {206, "[]"}, {404, `{"error":"ITEM_NOT_FOUND"}`},
	} {
		hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{Request: r, StatusCode: tc.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
		})}
		var reply apiReply
		status, data, err := call(core.WithExplicitPlay(t.Context()), hc, "https://provider.invalid", apiRequest{method: http.MethodGet, path: "/torrents/mylist", reply: &reply}, nil)
		if err != nil || status != tc.status || string(data) != tc.body || reply.status != tc.status {
			t.Errorf("status=%d body=%q reply=%d err=%v", status, data, reply.status, err)
		}
	}
}
