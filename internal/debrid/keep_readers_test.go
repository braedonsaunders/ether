package debrid

import (
	"context"
	"fmt"
	"os"
	"runtime/debug"
	"slices"
	"sort"
	"sync"
	"testing"
)

// Every test of the package runs under one more rule: no request of an
// admitted Keep add is read by one of Play's readers. A new reader on that
// path fails here without being named anywhere.
func TestMain(m *testing.M) {
	var mu sync.Mutex
	loose := map[string]string{}
	seen := func(ctx context.Context, r apiRequest) {
		if !slices.Contains(keepAdding, keepTicketOf(ctx).class) {
			return // a test's ticket for a kind Keep cannot add to
		}
		mu.Lock()
		defer mu.Unlock()
		loose[r.method+" "+r.path+"?"+r.query.Encode()] = string(debug.Stack())
	}
	keepLoose.Store(&seen)
	code := m.Run()
	mu.Lock()
	defer mu.Unlock()
	names := make([]string, 0, len(loose))
	for name := range loose {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		fmt.Printf("--- FAIL: a Keep add's request was read by Play: %s\n%s\n", name, loose[name])
		code = 1
	}
	os.Exit(code)
}
