package core

import "testing"

// Everybody who waits is told of each byte, and nobody twice.
func TestSourceTransferTellsAllWhoWait(t *testing.T) {
	outer, inner := 0, [2]int{}
	first := WithSourceProgress(t.Context(), &SourceProgress{Received: func(n int) { outer += n }, Read: func(int) {}})
	var transfer SourceTransfer
	for i := range inner { // two reads for the same caller
		ctx := WithReceived(first, func(n int) { inner[i] += n })
		if SourceProgressFrom(ctx).Read == nil {
			t.Error("the caller isn't told what was read any more")
		}
		defer transfer.Watch(ctx)()
	}
	alone := 0
	stop := transfer.Watch(WithReceived(t.Context(), func(n int) { alone += n }))
	transfer.Receive(5)
	stop()
	transfer.Receive(2)
	if outer != 7 || inner != [2]int{7, 7} || alone != 5 {
		t.Errorf("told of %d, %v and %d", outer, inner, alone)
	}
}
