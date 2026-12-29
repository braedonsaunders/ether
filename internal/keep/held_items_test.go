package keep

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// The items Keep has bound are found by torrent and account, however many
// torrents are asked for. One that is gone is not.
func TestHeldItems(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	hash := func(i int) string { return fmt.Sprintf("%040x", i) }
	for _, r := range []struct {
		hash          int
		account, item string
	}{{1, "a", "11"}, {1, "a", "12"}, {1, "b", "13"}, {2, "a", "21"}, {2, "a", "gone"}, {3, "a", ""}, {4, "a", "not asked for"}, {1200, "b", "31"}} {
		h := must(s.PutHold(ctx, Hold{Protocol: core.ProtocolTorrent, ContentKey: hash(r.hash), ReleaseID: "r"}))
		check(t, s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "p", AccountFP: r.account, ItemID: r.item, Origin: OriginAdded, Status: RoutePresent}))
	}
	must(db.ExecContext(ctx, `UPDATE keep_routes SET status=? WHERE item_id='gone'`, RouteGone))
	var asked []string
	for i := range 1201 {
		if i != 4 {
			asked = append(asked, hash(i))
		}
	}
	want := map[string]map[string][]string{
		"a": {hash(1): {"11", "12"}, hash(2): {"21"}},
		"b": {hash(1): {"13"}, hash(1200): {"31"}},
	}
	if got := must(s.HeldItems(ctx, asked)); !reflect.DeepEqual(got, want) {
		t.Errorf("%v, want %v", got, want)
	}
	if got := must(s.HeldItems(ctx, nil)); len(got) != 0 {
		t.Errorf("nothing asked for: %v", got)
	}
}
