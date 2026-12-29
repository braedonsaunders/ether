package debrid

import (
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// An answer that made something is never settled as one that made
// nothing. A definite failure needs: nothing made, the made item proven
// removed, the provider saying the item is gone or failed, or the content
// proven unusable. A not-cached answer naming a queue entry that is not
// proven removed is pending on that entry: a queue entry starts on its
// own, so Keep follows it (an unselected item does not, and stays failed
// as before). Every Keep kind; the receipt reads no kind.
func TestKeepReceiptMadeSomething(t *testing.T) {
	type answer struct {
		queue   bool // the answer named a queue entry, not an item
		removed bool // the add's removal of it was proven
	}
	for _, kind := range []string{config.DebridRealDebrid, config.DebridTorBox, config.DebridAllDebrid, config.DebridOffcloud} {
		for _, c := range []struct {
			name   string
			ans    *answer // nil: the answer named nothing
			noItem bool    // the answer proves nothing was made
			err    error
			want   KeepOutcome
		}{
			{"queue id, not cached, kept", &answer{queue: true}, false, core.ErrNotCached, KeepPending},
			{"queue id, private uncached, kept", &answer{queue: true}, false, core.ErrPrivateUncached, KeepPending},
			{"queue id, not cached, removed", &answer{queue: true, removed: true}, false, core.ErrNotCached, KeepFailed},
			{"queue id, gone", &answer{queue: true}, false, ErrGone, KeepFailed},
			{"queue id, not cached, unanswered", &answer{queue: true}, false, errors.Join(core.ErrNotCached, ErrTransport), KeepUncertain},
			{"queue id, blocked", &answer{queue: true}, false, ErrBlockedHash, KeepFailed},
			{"queue id, add refused", &answer{queue: true}, false, ErrAddRefused, KeepFailed},
			{"item id, not cached, kept", &answer{}, false, core.ErrNotCached, KeepFailed},
			{"item id, not cached, removed", &answer{removed: true}, false, core.ErrNotCached, KeepFailed},
			{"item id, gone", &answer{}, false, ErrGone, KeepFailed},
			{"item id, no video", &answer{}, false, errNoVideo, KeepFailed},
			{"item id, cached", &answer{}, false, nil, KeepReady},
			{"no id, refused", nil, true, ErrAddRefused, KeepRejected},
		} {
			t.Run(kind+"/"+c.name, func(t *testing.T) {
				tk := &keepTicket{sent: true, noItem: c.noItem}
				if a := c.ans; a != nil {
					att := &claimAttempt{id: "c1", state: claimAcked, removedOK: a.removed, itemKind: itemTorrent, itemID: "77"}
					if a.queue {
						att.itemKind, att.itemID, att.altID = itemQueued, "", "555"
					}
					tk.adds = []*claimAttempt{att}
					tk.result = keepResult{from: 0, to: 1}
				}
				p := Payload{}
				if c.err == nil {
					p.TorrentID = "77"
				}
				r := tk.receipt(KeepReceipt{Kind: kind}, p, c.err, false)
				if r.Outcome != c.want {
					t.Fatalf("outcome %s, want %s: %+v", r.Outcome, c.want, r)
				}
				if c.want == KeepPending && (r.QueueID != "555" || r.ItemKind != itemQueued || r.ClaimID != "c1") {
					t.Fatalf("pending without its queue entry: %+v", r)
				}
			})
		}
	}
}
