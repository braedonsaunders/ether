package match

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
)

// What the owner says while a step still searches counts for the add that the search
// leads to: Keep switched off, or the found release blocked or another one pinned.
func TestNoAddLeavesAgainstTheOwnersWord(t *testing.T) {
	for name, word := range map[string]func(*Sources, *bool){
		"nothing said":    func(*Sources, *bool) {},
		"switched off":    func(s *Sources, said *bool) { s.On = func() bool { return !*said } },
		"release blocked": func(s *Sources, said *bool) { s.Bars = func(core.RatingKey, core.Release) bool { return *said } },
	} {
		t.Run(name, func(t *testing.T) {
			s, j := execution(t)
			said, sent := false, 0
			word(&s, &said)
			search := s.Search
			s.Search = func(ctx context.Context, title *core.Title, p string) ([]core.Release, error) {
				rows, err := search(ctx, title, p)
				said = true
				return rows, err
			}
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				if err := authorize(ctx, id, q); err != nil {
					return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, err
				}
				sent++
				return debrid.KeepReceipt{Outcome: debrid.KeepPending, Sent: true, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
			}
			r := s.NewPass().Run(t.Context(), j)
			if r.Release != nil {
				r.Release()
			}
			if want := name == "nothing said"; (sent > 0) != want {
				t.Errorf("%d adds left", sent)
			}
		})
	}
}
