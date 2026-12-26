package mediabrowser

import (
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// A new Home's folders and the list of them change together. Whoever looks in between
// would find a folder in the old list that the new Home no longer has.
func TestHomeFoldersAndTheirListChangeTogether(t *testing.T) {
	i := &instance{protocol: "jellyfin"}
	viewer, cfg := &frontend.Viewer{ID: 1}, i.personalConfig()
	stop, apart := make(chan struct{}), int64(0)
	var reader sync.WaitGroup
	reader.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			i.personal.mu.Lock()
			if folders, list := i.personal.loaded["k"].gen, i.personal.items["k"].gen; folders != list {
				apart++
			}
			i.personal.mu.Unlock()
		}
	})
	for policy := range int64(20000) {
		i.rememberLoaded("k", personalHomeStamp{policy: policy}, nil, cfg, viewer, []personalShelf{{number: policy, wireID: "folder", name: "Folder"}})
	}
	close(stop)
	reader.Wait()
	if apart != 0 {
		t.Fatalf("the folders and their list were of different Homes %d times", apart)
	}
}
