package debrid

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

// A listing answered in part never permits an add, whoever reads it: the
// matcher's inventory carries an error, on its first reading and on its
// refresh, and the reading it leaves for others is partial too. The rows that
// were read stay in that reading and are nothing the matcher knows. The same listing answered whole has no error.
func TestKeepReadingsAreWhole(t *testing.T) {
	held := map[string]string{
		config.DebridRealDebrid: `[{"id":"7","hash":"` + testHash + `","status":"downloaded"}]`,
		config.DebridAllDebrid:  `{"status":"success","data":{"magnets":[{"id":7,"hash":"` + testHash + `","statusCode":4}]}}`,
		config.DebridTorBox:     `{"success":true,"data":[{"id":7,"hash":"` + testHash + `","download_state":"cached","download_finished":true,"download_present":true}]}`,
		config.DebridDebridLink: `{"success":true,"value":[{"id":"7","hashString":"` + testHash + `","status":100,"downloadPercent":100}]}`,
		config.DebridOffcloud:   `[{"requestId":"7","status":"downloaded","originalLink":"magnet:?xt=urn:btih:` + testHash + `"}]`,
		config.DebridTorrin:     `[{"id":"7","info_hash":"` + testHash + `","status":"complete"}]`,
	}
	for kind, policy := range keepPolicies {
		if policy.lists && held[kind] == "" {
			t.Errorf("no listing for %s", kind)
		}
	}
	for kind, body := range held {
		for _, status := range []int{http.StatusOK, http.StatusPartialContent} {
			t.Run(kind+"/"+http.StatusText(status), func(t *testing.T) {
				s, _ := obsService(t, []string{kind}, func(_ string, r *http.Request) (int, string) {
					if r.URL.Path == "/queued/getqueued" {
						return http.StatusOK, obsEmpty[r.URL.Path]
					}
					return status, body
				})
				var recorded []Observation
				ctx := WithKeepReadings(keepReadContext(t.Context()), obsClock, func(_ context.Context, o Observation) error {
					recorded = append(recorded, o)
					return nil
				})
				inv := readInventories(s, ctx)[0]
				s.ObserveKeepAccount(ctx, inv.ProviderID, obsClock)
				partial := status == http.StatusPartialContent
				for name, got := range map[string]KeepInventory{"first": inv, "refresh": inv.Refresh(ctx)} {
					if (len(got.Items[testHash]) == 0) != partial || !partial && got.Items[testHash][0] != (KeepItem{"7", ObservedFinished}) || errors.Is(got.Err, ErrListIncomplete) != partial || !partial && got.Err != nil {
						t.Errorf("%s: items %v, error %v", name, got.Items, got.Err)
					}
				}
				if len(recorded) != 2 { // the refresh takes the last reading
					t.Fatalf("%d readings recorded", len(recorded))
				}
				for i, o := range recorded {
					if (o.Coverage == CoveragePartial) != partial || o.CanProveAbsence() && partial || (o.Err != nil) != partial {
						t.Errorf("reading %d recorded with coverage %v: %v", i, o.Coverage, o.Err)
					}
				}
			})
		}
	}
}
